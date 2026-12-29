package auth

import (
	"errors"
	"net"
	"strings"

	"github.com/gliderlabs/ssh"
	"github.com/jumpserver/koko/pkg/cache"
	"github.com/jumpserver/koko/pkg/config"
	gossh "golang.org/x/crypto/ssh"

	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/sshcert"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

var authErr = errors.New("auth failed")

type SSHAuthFunc func(ctx ssh.Context, password, publicKey string) error

// FinishSSHAuth runs after every JumpServer authentication factor succeeds.
type FinishSSHAuth func(ssh.Context, gossh.KeyboardInteractiveChallenge) error

func SSHPasswordAndPublicKeyAuth(jmsService *service.JMService, finish FinishSSHAuth) SSHAuthFunc {
	needPasswordAuthErr := &ssh.PartialSuccessError{Next: ssh.ServerAuthCallbacks{
		PasswordCallback: func(ctx1 ssh.Context, pwd string) error {
			return SSHPasswordAndPublicKeyAuth(jmsService, finish)(ctx1, pwd, "")
		},
	}}
	needPublicKeyAuthErr := &ssh.PartialSuccessError{Next: ssh.ServerAuthCallbacks{
		PublicKeyCallback: func(ctx1 ssh.Context, pub ssh.PublicKey) error {
			key := string(gossh.MarshalAuthorizedKey(pub))
			return SSHPasswordAndPublicKeyAuth(jmsService, finish)(ctx1, "", key)
		},
	}}
	authenticate := func(ctx ssh.Context, password, publicKey string) error {
		if password == "" && publicKey == "" {
			logger.Errorf("SSH conn[%s] no password and publickey", ctx.SessionID())
			return authErr
		}
		remoteAddr, _, _ := net.SplitHostPort(ctx.RemoteAddr().String())
		username := ctx.User()
		if req, ok := parseDirectLoginReq(jmsService, ctx); ok {
			if req.IsToken() {
				if req.Authenticate(password) {
					if ctx.Err() != nil {
						return authErr
					}
					status, err := jmsService.CheckTokenStatus(req.ConnectToken.Id)
					// Core may have just consumed a one-time token for this handshake.
					// A token reused from another SSH connection must still be valid.
					if err != nil || status.Code != model.CodePermOk ||
						(req.tokenFromCache && status.Expired) || ctx.Err() != nil {
						logger.Errorf("SSH conn[%s] connection token authorization failed", ctx.SessionID())
						return authErr
					}
					ctx.SetValue(ContextKeyUser, &req.ConnectToken.User)
					logger.Infof("SSH conn[%s] %s for %s from %s", ctx.SessionID(),
						actionAccepted, username, remoteAddr)
					return nil
				} else {
					logger.Errorf("SSH conn[%s] token %s auth failed", ctx.SessionID(), req.ConnectToken.Id)
					return authErr
				}
			}
			username = req.User()
		}
		authMethod := "publickey"
		action := actionAccepted
		var res error
		if password != "" {
			authMethod = "password"
		}
		checkedUser := ctx.Value(ContextKeyCheckUsername)
		if authMethod == "publickey" && checkedUser == nil {
			//  Only the first public key authentication is used to check whether the username has a public key.
			ctx.SetValue(ContextKeyCheckUsername, true)
			if pendingUser, err := jmsService.GetUserByUsername(username); err == nil {
				if !pendingUser.HasPublicKeys {
					logger.Infof("SSH conn[%s] user %s has no public keys", ctx.SessionID(), username)
					return authErr
				}
			} else {
				logger.Debugf("SSH conn[%s] user %s check public keys failed: %s",
					ctx.SessionID(), username, err)
			}
		}
		conf := config.GetConf()
		authCount := 0
		currentNeedAuthMethod := "publickey"
		if countVal := ctx.Value(ContextKeyAuthCount); countVal != nil {
			authCount = countVal.(int)
		}
		if authVal := ctx.Value(ContextKeyCurrentAuth); authVal != nil {
			currentNeedAuthMethod = authVal.(string)
		} else {
			ctx.SetValue(ContextKeyCurrentAuth, currentNeedAuthMethod)
		}
		if conf.ForceMultiAuth && authMethod != currentNeedAuthMethod {
			logger.Errorf("SSH conn[%s] force multiauth current auth method %s mismatch %s",
				ctx.SessionID(), currentNeedAuthMethod, authMethod)
			return needPublicKeyAuthErr
		}
		newClient := jmsService.CloneClient()
		var accessKey model.AccessKey
		_ = accessKey.LoadFromFile(conf.AccessKeyFilePath)
		userClient := service.NewUserClient(
			service.UserClientUsername(username),
			service.UserClientRemoteAddr(remoteAddr),
			service.UserClientLoginType("T"),
			service.UserClientHttpClient(&newClient),
			service.UserClientSvcSignKey(accessKey),
			service.UserClientPassword(password),
			service.UserClientPublicKey(publicKey),
		)
		userAuthClient := &UserAuthClient{
			UserClient:  userClient,
			authOptions: make(map[string]authOptions),
		}
		ctx.SetValue(ContextKeyClient, userAuthClient)
		logger.Infof("SSH conn[%s] authenticating user %s %s", ctx.SessionID(), username, authMethod)
		user, authStatus := userAuthClient.Authenticate(ctx)
		switch authStatus {
		case authSuccess:
			ctx.SetValue(ContextKeyUser, &user)
			if conf.ForceMultiAuth && authMethod == "publickey" {
				res = needPasswordAuthErr
				ctx.SetValue(ContextKeyCurrentAuth, "password")
				action = actionPartialAccepted
			}
		case authConfirmRequired, authMFARequired:
			action = actionPartialAccepted
			ctx.SetValue(ContextKeyAuthStatus, authStatus)
			platformDone := false
			res = &ssh.PartialSuccessError{Next: ssh.ServerAuthCallbacks{
				KeyboardInteractiveCallback: func(ctx ssh.Context, ask gossh.KeyboardInteractiveChallenge) error {
					// A retry after a failed finish must not repeat the platform check.
					if !platformDone {
						if err := SSHKeyboardInteractiveAuth(ctx, ask); err != nil {
							return err
						}
						platformDone = true
					}
					return finish(ctx, ask)
				},
			}}
		default:
			action = actionFailed
			res = authErr
			if conf.ForceMultiAuth && authMethod == "publickey" {
				authCount++
				if authCount < 3 {
					ctx.SetValue(ContextKeyAuthCount, authCount)
					res = needPublicKeyAuthErr
				}
			}
		}
		logger.Infof("SSH conn[%s] %s %s for %s from %s", ctx.SessionID(),
			action, authMethod, username, remoteAddr)
		return res
	}
	return func(ctx ssh.Context, password, publicKey string) error {
		err := authenticate(ctx, password, publicKey)
		if publicKey != "" {
			// PublicKeyCallback also answers unsigned key queries, so keep its
			// result until VerifiedPublicKeyAuth sees a valid signature.
			var next *ssh.PartialSuccessError
			if err != nil && !errors.As(err, &next) {
				return err
			}
			ctx.SetValue(pendingPublicKeyKey{}, pendingPublicKey{key: publicKey, next: next})
			return nil
		}
		if err != nil {
			return err
		}
		return finish(ctx, nil)
	}
}

type pendingPublicKeyKey struct{}

type pendingPublicKey struct {
	key  string
	next *ssh.PartialSuccessError
}

// VerifiedPublicKeyAuth completes the public key accepted last: x/crypto caches
// a single key result, so any other key is offered to PublicKeyCallback again.
func VerifiedPublicKeyAuth(ctx ssh.Context, key gossh.PublicKey, finish FinishSSHAuth) error {
	pending, ok := ctx.Value(pendingPublicKeyKey{}).(pendingPublicKey)
	if !ok || pending.key != string(gossh.MarshalAuthorizedKey(key)) {
		return authErr
	}
	ctx.SetValue(pendingPublicKeyKey{}, nil)
	if pending.next != nil {
		return pending.next
	}
	return finish(ctx, nil)
}

func SSHKeyboardInteractiveAuth(ctx ssh.Context, challenger gossh.KeyboardInteractiveChallenge) error {
	if value, ok := ctx.Value(ContextKeyAuthFailed).(*bool); ok && *value {
		return authErr
	}

	username := GetUsernameFromSSHCtx(ctx)
	client, ok := ctx.Value(ContextKeyClient).(*UserAuthClient)
	if !ok {
		logger.Errorf("SSH conn[%s] user %s Mfa Auth failed: not found session client.",
			ctx.SessionID(), username)
		return authErr
	}
	status, ok2 := ctx.Value(ContextKeyAuthStatus).(StatusAuth)
	if !ok2 {
		logger.Errorf("SSH conn[%s] user %s unknown auth", ctx.SessionID(), username)
		return authErr
	}
	var checkAuth func(ssh.Context, gossh.KeyboardInteractiveChallenge) bool
	switch status {
	case authConfirmRequired:
		checkAuth = client.CheckConfirmAuth
	case authMFARequired:
		checkAuth = client.CheckMFAAuth
	default:
		return authErr
	}
	if checkAuth != nil && checkAuth(ctx, challenger) {
		return nil
	}
	return authErr
}

const (
	ContextKeyUser   = "CONTEXT_USER"
	ContextKeyClient = "CONTEXT_CLIENT"

	ContextKeyAuthStatus = "CONTEXT_AUTH_STATUS"

	ContextKeyAuthFailed = "CONTEXT_AUTH_FAILED"

	ContextKeyDirectLoginFormat = "CONTEXT_DIRECT_LOGIN_FORMAT"

	ContextKeyCheckUsername = "CONTEXT_CHECK_USERNAME"

	ContextKeyCurrentAuth = "CONTEXT_CURRENT_AUTH"

	ContextKeyAuthCount = "CONTEXT_AUTH_COUNT"
)

type DirectLoginAssetReq struct {
	Username        string
	Protocol        string
	AccountUsername string
	AssetTarget     string
	ConnectToken    *model.ConnectToken
	tokenFromCache  bool
}

func (d *DirectLoginAssetReq) Authenticate(password string) bool {
	return d.ConnectToken.Value == password
}

func (d *DirectLoginAssetReq) IsToken() bool {
	return d.ConnectToken != nil
}

func (d *DirectLoginAssetReq) User() string {
	if d.IsToken() && d.ConnectToken.User.ID != "" {
		return d.ConnectToken.User.Username
	}
	return d.Username
}

const (
	SeparatorATSign   = "@"
	SeparatorHashMark = "#"

	/*
		格式为: JMS-{token}

	*/
	tokenPrefix = "JMS-"
)

func IsTokenLoginUsername(username string) bool {
	return strings.HasPrefix(username, tokenPrefix)
}

const (
	sshProtocolLen  = 3
	withProtocolLen = 4
)

func parseUserFormatBySeparator(s, Separator string) (DirectLoginAssetReq, bool) {
	authInfos := strings.Split(s, Separator)
	var req DirectLoginAssetReq
	switch len(authInfos) {
	case sshProtocolLen:
		req = DirectLoginAssetReq{
			Username:        authInfos[0],
			Protocol:        model.ProtocolSSH,
			AccountUsername: authInfos[1],
			AssetTarget:     authInfos[2],
		}
	case withProtocolLen:
		req = DirectLoginAssetReq{
			Username:        authInfos[0],
			Protocol:        authInfos[1],
			AccountUsername: authInfos[2],
			AssetTarget:     authInfos[3],
		}
	default:
		return DirectLoginAssetReq{}, false

	}
	return req, true
}

func ParseDirectUserFormat(s string) (DirectLoginAssetReq, bool) {
	for _, separator := range []string{SeparatorATSign, SeparatorHashMark} {
		if req, ok := parseUserFormatBySeparator(s, separator); ok {
			return req, true
		}
	}
	return DirectLoginAssetReq{}, false
}

func GetUsernameFromSSHCtx(ctx ssh.Context) string {
	if directReq, ok := ctx.Value(ContextKeyDirectLoginFormat).(*DirectLoginAssetReq); ok {
		return directReq.Username
	}
	username := ctx.User()
	if req, ok := ParseDirectUserFormat(username); ok {
		username = req.Username
		ctx.SetValue(ContextKeyDirectLoginFormat, &req)
	}
	return username
}

func parseDirectLoginReq(jmsService *service.JMService, ctx ssh.Context) (*DirectLoginAssetReq, bool) {
	if req, ok := ctx.Value(ContextKeyDirectLoginFormat).(*DirectLoginAssetReq); ok {
		return req, true
	}
	if req, ok := parseJMSTokenLoginReq(jmsService, ctx); ok {
		ctx.SetValue(ContextKeyDirectLoginFormat, req)
		return req, true
	}
	if req, ok := parseUsernameFormatReq(ctx); ok {
		ctx.SetValue(ContextKeyDirectLoginFormat, req)
		return req, true
	}
	return nil, false
}

func parseJMSTokenLoginReq(jmsService *service.JMService, ctx ssh.Context) (*DirectLoginAssetReq, bool) {
	if IsTokenLoginUsername(ctx.User()) {
		token := strings.TrimPrefix(ctx.User(), tokenPrefix)
		key := cache.CreateAddrCacheKey(ctx.RemoteAddr(), token)
		if connectToken := cache.TokenCacheInstance.Get(key); connectToken != nil {
			// A certificate key pair belongs to one SSH connection. Never reuse
			// it from the connection-token cache; reusable tokens ask Core for a
			// fresh certificate instead.
			if !connectToken.Account.IsSSHCertificate() {
				req := DirectLoginAssetReq{
					ConnectToken:   connectToken,
					Protocol:       connectToken.Protocol,
					tokenFromCache: true,
				}
				return &req, true
			}
		}
		if connectToken, err := sshcert.GetConnectTokenInfo(jmsService, token, true); err == nil {
			if connectToken.Account.IsSSHCertificate() {
				go func() {
					<-ctx.Done()
					connectToken.ClearSSHCertificateCredential()
				}()
			}
			req := DirectLoginAssetReq{ConnectToken: &connectToken,
				Protocol: connectToken.Protocol}
			return &req, true
		} else {
			logger.Errorf("Check user token %s failed: %s", ctx.User(), err)
		}
	}
	return nil, false
}

func parseUsernameFormatReq(ctx ssh.Context) (*DirectLoginAssetReq, bool) {
	if req, ok := ParseDirectUserFormat(ctx.User()); ok {
		return &req, true
	}
	return nil, false
}
