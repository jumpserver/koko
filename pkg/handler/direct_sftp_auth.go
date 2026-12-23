package handler

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	gossh "golang.org/x/crypto/ssh"

	"github.com/jumpserver/koko/pkg/auth"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/pkg/sshcert"
)

const directSFTPInteractiveGrace = 2 * time.Minute

type directSFTPKey struct{}

type directSFTPConnection struct {
	token  *model.ConnectToken
	client *srvconn.SSHClient
}

// prepareDirectSFTP connects to the asset while the SSH client can still answer
// the asset's keyboard-interactive prompts, and keeps the client for SFTPHandler.
func (s *Server) prepareDirectSFTP(ctx ssh.Context, ask gossh.KeyboardInteractiveChallenge) error {
	req, ok := ctx.Value(auth.ContextKeyDirectLoginFormat).(*auth.DirectLoginAssetReq)
	if !ok || req.Protocol != model.ProtocolSFTP {
		return nil
	}
	if _, ok := ctx.Value(directSFTPKey{}).(*directSFTPConnection); ok {
		return nil
	}
	user, ok := ctx.Value(auth.ContextKeyUser).(*model.User)
	if !ok || user.ID == "" {
		return nil
	}
	token := req.ConnectToken
	if token == nil {
		// Ambiguous asset/account or non-auto-login account: SFTPHandler keeps
		// its existing directory listing and error reporting.
		if token = s.resolveDirectSFTPToken(ctx, user, req); token == nil {
			return nil
		}
	}
	password := ""
	if !token.Account.IsSSHKey() && !token.Account.IsSSHCertificate() {
		password = token.Account.Secret
	}
	var asked atomic.Bool
	err := directSFTPHandshake(ctx, config.GetConf().SSHTimeout, ask, func(handshakeCtx context.Context, challenge gossh.KeyboardInteractiveChallenge) error {
		forward := func(user, instruction string, questions []string, echo []bool) ([]string, error) {
			asked.Store(true)
			return challenge(user, instruction, questions, echo)
		}
		opts := []srvconn.SSHClientOption{srvconn.SSHClientKeyboardAuth(assetSFTPChallenge(password, forward))}
		if proxy.IsMFAPlatform(&token.Platform) {
			opts = append(opts, srvconn.SSHClientKeyboardOnly())
		}
		// Timeout 0: handshakeCtx bounds the connection, so time spent answering
		// asset prompts does not count against SSHTimeout.
		client, err := srvconn.NewSSHClientWithTokenContext(handshakeCtx, token, 0, opts...)
		if err != nil {
			return err
		}
		lifetime, cancel := context.WithDeadline(ctx, time.Unix(int64(token.ExpireAt)+1, 0))
		context.AfterFunc(lifetime, func() {
			cancel()
			_ = client.Close()
		})
		ctx.SetValue(directSFTPKey{}, &directSFTPConnection{token: token, client: client})
		return nil
	})
	var partial *ssh.PartialSuccessError
	if err != nil && !errors.As(err, &partial) && !asked.Load() {
		// Nothing was asked of the user: let SFTPHandler connect and report the error.
		logger.Infof("SSH conn[%s] direct SFTP asset handshake failed: %s", ctx.SessionID(), err)
		return nil
	}
	return err
}

func (s *Server) resolveDirectSFTPToken(ctx ssh.Context, user *model.User,
	req *auth.DirectLoginAssetReq) *model.ConnectToken {
	selectedAssets, err := s.getMatchedAssetsByDirectReq(user, req)
	if err != nil || len(selectedAssets) != 1 {
		return nil
	}
	permAssetDetail, err := s.jmsService.GetUserPermAssetDetailById(user.ID, selectedAssets[0].ID)
	if err != nil || !permAssetDetail.SupportProtocol(model.ProtocolSFTP) {
		return nil
	}
	if token, err := s.directPersonalToken(ctx, user, req, nil); err != nil {
		return nil
	} else if token != nil {
		return token
	}
	selectAccounts, err := s.getMatchedAccounts(user, req, permAssetDetail)
	if err != nil || len(selectAccounts) != 1 {
		return nil
	}
	selectAccount := selectAccounts[0]
	switch selectAccount.Username {
	case model.InputUser, model.DynamicUser, model.ANONUser:
		return nil
	}
	remoteAddr, _, _ := net.SplitHostPort(ctx.RemoteAddr().String())
	tokenInfo, err := s.jmsService.CreateSuperConnectToken(&service.SuperConnectTokenReq{
		UserId:        user.ID,
		AssetId:       permAssetDetail.ID,
		Account:       selectAccount.Alias,
		Protocol:      model.ProtocolSFTP,
		ConnectMethod: model.ProtocolSSH,
		RemoteAddr:    remoteAddr,
	})
	if err != nil {
		return nil
	}
	connectToken, err := sshcert.GetConnectTokenInfo(s.jmsService, tokenInfo.ID, true)
	if err != nil {
		return nil
	}
	return &connectToken
}

// Continue on the current keyboard-interactive round when JumpServer itself
// required MFA. Otherwise start one only if the asset actually asks a question.
func directSFTPHandshake(ctx ssh.Context, timeout int, ask gossh.KeyboardInteractiveChallenge,
	connect func(context.Context, gossh.KeyboardInteractiveChallenge) error) error {
	initialTimeout := time.Duration(timeout) * time.Second
	if initialTimeout <= 0 {
		initialTimeout = time.Minute
	}
	interactiveTimeout := max(initialTimeout, directSFTPInteractiveGrace)
	runWithAsk := func(challenge gossh.KeyboardInteractiveChallenge) error {
		handshakeCtx, cancel := context.WithCancel(ctx)
		timer := time.AfterFunc(initialTimeout, cancel)
		defer timer.Stop()
		defer cancel()
		return connect(handshakeCtx, func(user, instruction string, questions []string, echo []bool) ([]string, error) {
			timer.Reset(interactiveTimeout)
			return challenge(user, instruction, questions, echo)
		})
	}
	if ask != nil {
		return runWithAsk(ask)
	}

	handshakeCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(initialTimeout, cancel)
	needsInput := make(chan struct{})
	challenger := make(chan gossh.KeyboardInteractiveChallenge)
	done := make(chan struct{})
	var result error
	go func() {
		defer close(done)
		defer timer.Stop()
		defer cancel()
		var forward gossh.KeyboardInteractiveChallenge
		result = connect(handshakeCtx, func(user, instruction string, questions []string, echo []bool) ([]string, error) {
			if err := handshakeCtx.Err(); err != nil {
				return nil, err
			}
			timer.Reset(interactiveTimeout)
			if forward == nil {
				close(needsInput)
				select {
				case forward = <-challenger:
				case <-handshakeCtx.Done():
					return nil, handshakeCtx.Err()
				}
			}
			return forward(user, instruction, questions, echo)
		})
	}()
	select {
	case <-done:
		return result
	case <-needsInput:
		var first sync.Once
		return &ssh.PartialSuccessError{Next: ssh.ServerAuthCallbacks{
			KeyboardInteractiveCallback: func(_ ssh.Context, challenge gossh.KeyboardInteractiveChallenge) error {
				usedInitial := false
				first.Do(func() {
					usedInitial = true
					select {
					case challenger <- challenge:
						// The SSH library owns challenge for this callback's duration.
						// Wait until the asset finishes every round before returning.
						<-done
					case <-done:
					}
				})
				if usedInitial {
					return result
				}
				return runWithAsk(challenge)
			},
		}}
	}
}

// Auto-fill standard hidden password prompts while forwarding OTP/MFA and
// localized or compound prompts to the user.
func assetSFTPChallenge(password string, ask gossh.KeyboardInteractiveChallenge) gossh.KeyboardInteractiveChallenge {
	return func(user, instruction string, questions []string, echo []bool) ([]string, error) {
		if len(questions) != len(echo) {
			return nil, errors.New("invalid SFTP challenge")
		}
		answers := make([]string, len(questions))
		var pending []string
		var flags []bool
		var indexes []int
		for i, question := range questions {
			if password != "" && isAssetPasswordPrompt(question, echo[i]) {
				answers[i] = password
				continue
			}
			pending = append(pending, question)
			flags = append(flags, echo[i])
			indexes = append(indexes, i)
		}
		if len(pending) == 0 {
			return answers, nil
		}
		reply, err := ask(user, instruction, pending, flags)
		if err != nil {
			return nil, err
		}
		if len(reply) != len(pending) {
			return nil, errors.New("unexpected number of SFTP challenge answers")
		}
		for j, index := range indexes {
			answers[index] = reply[j]
		}
		return answers, nil
	}
}

func isAssetPasswordPrompt(question string, echo bool) bool {
	if echo {
		return false
	}
	label := strings.ToLower(strings.TrimSpace(strings.TrimRight(strings.TrimSpace(question), ":：")))
	return label == "password" ||
		strings.HasSuffix(label, "'s password") ||
		strings.HasSuffix(label, ") password")
}
