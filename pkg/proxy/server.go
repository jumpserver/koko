package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/term"

	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/koko/sdk-go/storage"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/exchange"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/session"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/pkg/sshcert"
	"github.com/jumpserver/koko/pkg/utils"
	"github.com/jumpserver/koko/pkg/x11"
	"github.com/jumpserver/koko/pkg/zmodem"
)

var (
	ErrMissClient      = errors.New("the protocol client has not installed")
	ErrUnMatchProtocol = errors.New("the protocols are not matched")
	ErrAPIFailed       = errors.New("api failed")
	ErrPermission      = errors.New("no permission")
	ErrNoAuthInfo      = errors.New("no auth info")
)

const localIP = "127.0.0.1"

func NewServer(conn UserConnection, jmsService *service.JMService, opts ...ConnectionOption) (*Server, error) {
	connOpts := &ConnectionOptions{}
	for _, setter := range opts {
		setter(connOpts)
	}
	lang := connOpts.getLang()
	protocol := connOpts.authInfo.Protocol
	asset := connOpts.authInfo.Asset
	account := connOpts.authInfo.Account
	if err := srvconn.IsSupportedProtocol(protocol); err != nil {
		logger.Errorf("Conn[%s] checking protocol %s failed: %s", conn.ID(),
			protocol, err)
		var errMsg string
		switch {
		case errors.As(err, &srvconn.ErrNoClient{}):
			errMsg = lang.T("%s protocol client not installed.")
			errMsg = fmt.Sprintf(errMsg, protocol)
			err = fmt.Errorf("%w: %s", ErrMissClient, err)
		default:
			errMsg = lang.T("HandleTask does not support protocol %s, please use web terminal to access")
			errMsg = fmt.Sprintf(errMsg, protocol)
			err = fmt.Errorf("%w: %s", ErrUnMatchProtocol, err)
		}
		utils.IgnoreErrWriteString(conn, utils.WrapperWarn(errMsg))
		return nil, err
	}
	if !asset.IsSupportProtocol(protocol) {
		msg := lang.T("Account <%s> and asset <%s> protocol are inconsistent.")
		msg = fmt.Sprintf(msg, account.Username, asset.Address)
		utils.IgnoreErrWriteString(conn, utils.WrapperWarn(msg))
		return nil, fmt.Errorf("%w: %s", ErrUnMatchProtocol, msg)
	}
	terminalConf, err := jmsService.GetTerminalConfig()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAPIFailed, err)
	}
	assetName := asset.String()
	if connOpts.k8sContainer != nil {
		assetName = connOpts.k8sContainer.K8sName(asset.Name)
	}

	apiSession, err := session.NewConnectionInfo(connOpts.authInfo,
		conn.RemoteAddr(),
		model.LabelField(conn.LoginFrom()),
		model.NORMALType,
	)
	if err != nil {
		return nil, err
	}
	apiSession.Asset = assetName
	apiSession.LangCode = connOpts.i18nLang
	apiSessionRef := &apiSession

	if !connOpts.authInfo.Actions.EnableConnect() {
		msg := lang.T("You don't have permission login %s")
		msg = utils.WrapperWarn(fmt.Sprintf(msg, connOpts.TerminalTitle()))
		utils.IgnoreErrWriteString(conn, msg)
		return nil, ErrPermission
	}

	commandACLs := session.OrderedCommandACLs(connOpts.authInfo.CommandFilterACLs)
	if isDatabaseProtocol(protocol) {
		if err := validateDatabaseACLs(commandACLs); err != nil {
			return nil, err
		}
	}
	commandCount := NewCommandCount(jmsService, apiSession.ID)
	return &Server{
		ID:            apiSessionRef.ID,
		UserConn:      conn,
		jmsService:    jmsService,
		connOpts:      connOpts,
		account:       &account,
		suFromAccount: account.SuFrom,
		terminalConf:  &terminalConf,
		gateway:       connOpts.authInfo.Gateway,
		sessionInfo:   apiSessionRef,
		commandACLs:   commandACLs,
		commandCount:  commandCount,
		CreateSessionCallback: func() error {
			apiSessionRef.DateStart = common.NewNowUTCTime()
			_, err2 := jmsService.CreateSession(*apiSessionRef)
			return err2
		},
		ConnectedFailedCallback: func(err error) error {
			_, err1 := jmsService.SessionFailed(apiSessionRef.ID, err)
			return err1
		},
		DisConnectedCallback: commandCount.Finish,
	}, nil
}

type Server struct {
	ID         string
	UserConn   UserConnection
	jmsService *service.JMService

	connOpts *ConnectionOptions

	account *model.Account

	suFromAccount *model.BaseAccount

	terminalConf *model.TerminalConfig
	gateway      *model.Gateway

	sessionInfo  *model.Session
	commandACLs  model.CommandACLs
	commandCount *CommandCount

	backgroundRecorderMu     sync.Mutex
	backgroundRecorder       *CommandRecorder
	backgroundRecorderClosed bool
	agentToolGrantMu         sync.Mutex
	agentToolGrant           *agentToolCommandGrant
	operationPaused          atomic.Bool
	permission               session.PermissionGrace
	backgroundActiveAt       atomic.Int64

	cacheSSHConnection *srvconn.SSHConnection
	x11Ctx             context.Context
	x11Replay          *ReplyRecorder

	CreateSessionCallback   func() error
	ConnectedFailedCallback func(err error) error
	DisConnectedCallback    func() error

	keyboardMode int32

	OnSessionInfo     func(info *SessionInfo)
	OnSSHClient       func(client *srvconn.SSHClient)
	OnWinRMConnection func(conn *srvconn.WinRMConnection)
	// SessionEndReason is available after Proxy returns.
	SessionEndReason model.SessionLifecycleReasonErr
	// ConnectionError retains the cause when setup fails before a session starts.
	ConnectionError error
	// ConnectionErrorShown reports that Proxy already wrote the cause to the terminal.
	ConnectionErrorShown bool

	BroadcastEvent func(event *exchange.RoomMessage)
}

type SessionInfo struct {
	SFTPParent      string                 `json:"sftpParent,omitempty"`
	Session         *model.Session         `json:"session"`
	Perms           *model.Permission      `json:"permission"`
	ClipboardPolicy *model.ClipboardPolicy `json:"clipboard_policy,omitempty"`

	BackspaceAsCtrlH *bool `json:"backspaceAsCtrlH,omitempty"`
	CtrlCAsCtrlZ     bool  `json:"ctrlCAsCtrlZ"`

	ThemeName string `json:"themeName"`
}

type CommandACLDecision struct {
	FromReview bool
	Action     model.CommandAction
	ACLID      string
	ItemID     string
	Name       string
	Matched    string
	DetailURL  string
	Reviewers  []string
	Processor  string
	Reviewed   bool

	// ReviewClosed distinguishes a canceled Core ticket from a reviewer rejection.
	ReviewClosed bool
}

type agentToolCommandGrant struct {
	command  string
	decision CommandACLDecision
	expires  time.Time
}

// Validate and compile the database session's private copy before accepting input.
func validateDatabaseACLs(rules model.CommandACLs) error {
	for i := range rules {
		rule := &rules[i]
		if rule.ID == "" {
			return errors.New("database command ACL is missing its ID")
		}
		switch rule.Action {
		case model.ActionAccept, model.ActionReject, model.ActionReview, model.ActionWarning, model.ActionNotifyAndWarn:
		default:
			return errors.New("unsupported database command ACL action")
		}
		for j := range rule.CommandGroups {
			item := &rule.CommandGroups[j]
			if item.RePattern == "" || item.Pattern() == nil {
				return errors.New("invalid database command ACL pattern")
			}
		}
	}
	return nil
}

func (s *Server) MatchCommandACL(command string) CommandACLDecision {
	var shell bool
	if s.connOpts != nil && s.connOpts.authInfo != nil {
		token := s.connOpts.authInfo
		shell = session.UsesShellACL(token.Protocol, &token.Platform)
	}
	return matchCommandACL(s.commandACLs, command, shell)
}

func matchCommandACL(rules model.CommandACLs, command string, shell bool) CommandACLDecision {
	match := session.MatchCommandACL(rules, command, shell)
	if match.ACL == nil {
		return CommandACLDecision{Action: model.ActionUnknown}
	}
	return CommandACLDecision{
		Action: match.ACL.Action, ACLID: match.ACL.ID, ItemID: match.Item.ID,
		Name: match.ACL.Name, Matched: match.Text,
	}
}

func (s *Server) AuthorizeAgentToolCommand(
	command string, decision *CommandACLDecision,
) {
	if decision == nil || decision.Action == model.ActionUnknown {
		return
	}
	s.agentToolGrantMu.Lock()
	s.agentToolGrant = &agentToolCommandGrant{
		command: strings.TrimSpace(command), decision: *decision,
		expires: time.Now().Add(2 * time.Minute),
	}
	s.agentToolGrantMu.Unlock()
}

func (s *Server) consumeAgentToolCommandGrant(
	command string,
) (CommandACLDecision, bool) {
	s.agentToolGrantMu.Lock()
	defer s.agentToolGrantMu.Unlock()
	grant := s.agentToolGrant
	if grant == nil {
		return CommandACLDecision{}, false
	}
	if time.Now().After(grant.expires) {
		s.agentToolGrant = nil
		return CommandACLDecision{}, false
	}
	if strings.TrimSpace(command) != grant.command {
		return CommandACLDecision{}, false
	}
	s.agentToolGrant = nil
	return grant.decision, true
}

func (s *Server) RevokeAgentToolCommand(command string) {
	s.agentToolGrantMu.Lock()
	if s.agentToolGrant != nil &&
		s.agentToolGrant.command == strings.TrimSpace(command) {
		s.agentToolGrant = nil
	}
	s.agentToolGrantMu.Unlock()
}

func (s *Server) ReviewCommand(
	ctx context.Context, decision CommandACLDecision, command string,
	onProgress func(CommandACLDecision), actorID string,
) (CommandACLDecision, error) {
	if err := ctx.Err(); err != nil {
		return decision, err
	}
	if s.isDatabaseSession() {
		var reviewable bool
		command, reviewable = s.databaseDisplayInput(command)
		if !reviewable {
			return decision, errors.New("database command cannot be safely displayed for review")
		}
	}
	return s.reviewDisplayCommand(ctx, decision, command, onProgress, actorID)
}

func (s *Server) reviewDisplayCommand(
	ctx context.Context, decision CommandACLDecision, command string,
	onProgress func(CommandACLDecision), actorID string,
) (CommandACLDecision, error) {
	// Core attributes the ticket to the session owner and retains 4090 Unicode characters.
	if actorID == "" || s.connOpts == nil || s.connOpts.authInfo == nil || actorID != s.connOpts.authInfo.User.ID {
		return decision, errors.New("only the session owner can submit a command for review")
	}
	if !utf8.ValidString(command) || utf8.RuneCountInString(command) > 4090 {
		return decision, errors.New("command review requires valid UTF-8 text of at most 4090 characters")
	}
	ticket, err := session.SubmitCommandReview(s.jmsService, s.ID, decision.ACLID, command, s.connOpts.getLang())
	if err != nil {
		return decision, err
	}
	decision.DetailURL = ticket.TicketDetailUrl
	decision.Reviewers = ticket.Reviewers
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	status, err := session.PollCommandReview(func() (model.TicketState, error) {
		if onProgress != nil {
			onProgress(decision)
		}
		select {
		case <-ctx.Done():
			return model.TicketState{}, ctx.Err()
		case <-ticker.C:
		}
		status, checkErr := s.jmsService.CheckConfirmStatusByRequestInfo(ticket.CheckReq)
		if err := ctx.Err(); err != nil {
			return status, err
		}
		if checkErr == nil {
			decision.Processor = status.Processor
		}
		return status, checkErr
	}, func(status model.TicketState, err error) bool {
		if ctx.Err() != nil {
			return false
		}
		if errors.Is(err, session.ErrUnknownCommandReviewState) {
			logger.Errorf("Session %s: unknown agent tool review status %s", s.ID, status.Status)
		} else {
			logger.Errorf("Session %s: check agent tool command review failed: %s", s.ID, err)
		}
		return true
	})
	if err != nil {
		if closeErr := s.jmsService.CancelConfirmByRequestInfo(ticket.CloseReq); closeErr != nil {
			logger.Errorf("Session %s: failed to withdraw command review ticket: %s", s.ID, closeErr)
		}
		if contextErr := ctx.Err(); contextErr != nil {
			err = contextErr
		}
		return decision, err
	}
	decision.Action = model.ActionReject
	decision.FromReview = true
	decision.ReviewClosed = status.State == model.TicketClosed
	if status.State == model.TicketApproved {
		decision.Action = model.ActionAccept
		decision.Reviewed = true
	}
	return decision, nil
}

func (s *Server) RecordBackgroundCommand(
	command, output string, exitCode *int, decision *CommandACLDecision,
) {
	riskLevel := int64(model.NormalLevel)
	aclID, itemID := "", ""
	if decision != nil {
		aclID, itemID = decision.ACLID, decision.ItemID
		switch {
		case decision.ReviewClosed:
			riskLevel = model.ReviewCancel
		case decision.Reviewed:
			riskLevel = model.ReviewAccept
		default:
			switch decision.Action {
			case model.ActionReject:
				riskLevel = model.RejectLevel
				if decision.FromReview {
					riskLevel = model.ReviewReject
				}
			case model.ActionReview:
				riskLevel = model.ReviewCancel
			case model.ActionWarning, model.ActionNotifyAndWarn:
				riskLevel = model.WarningLevel
			}
		}
	}
	if s.isDatabaseSession() {
		command, _ = s.databaseDisplayInput(command)
		// The driver never received this tool request. Its error can contain
		// unmasked values; keep only the attribution and ACL decision.
		output = "[database tool request] source=ai actor_id=" + s.connOpts.authInfo.User.ID + databaseACLMetadata(aclID, itemID)
	}
	if exitCode != nil {
		output = fmt.Sprintf("[exit %d]\n%s", *exitCode, output)
	}
	if len(output) > maxBufSize {
		output = output[:maxBufSize]
	}
	now := time.Now()
	record := &model.Command{
		SessionID: s.sessionInfo.ID, OrgID: s.sessionInfo.OrgID,
		Input: command, Output: output,
		User: s.sessionInfo.User + " - AI", Server: s.sessionInfo.Asset,
		Account: s.sessionInfo.Account, Timestamp: now.Unix(),
		RiskLevel: riskLevel, CmdFilterAclId: aclID, CmdGroupId: itemID,
		DateCreated: now.UTC(),
	}
	s.recordBackgroundCommand(record)
}

func (s *Server) recordBackgroundCommand(record *model.Command) {
	s.backgroundRecorderMu.Lock()
	defer s.backgroundRecorderMu.Unlock()
	if s.backgroundRecorder == nil {
		s.backgroundRecorder = s.GetCommandRecorder()
	}
	s.backgroundRecorder.Record(record)
	// A cancelled AI call can finish after the terminal has disconnected.
	// Flush its final audit rather than leave a new recorder running forever.
	if s.backgroundRecorderClosed {
		s.backgroundRecorder.End()
		s.backgroundRecorder = nil
	}
}

func (s *Server) CloseBackgroundRecorder() {
	s.backgroundRecorderMu.Lock()
	s.backgroundRecorderClosed = true
	recorder := s.backgroundRecorder
	s.backgroundRecorder = nil
	s.backgroundRecorderMu.Unlock()
	if recorder != nil {
		recorder.End()
		recorder.Wait()
	}
}

func (s *Server) IsKeyboardMode() bool {
	return atomic.LoadInt32(&s.keyboardMode) == 1
}

func (s *Server) SupportsBackgroundExecution() bool {
	if s.suFromAccount != nil {
		return false
	}
	switch s.connOpts.authInfo.Protocol {
	case srvconn.ProtocolSSH, srvconn.ProtocolWinRM:
		return true
	default:
		return false
	}
}

func (s *Server) CheckBackgroundExecution() error {
	if err := s.CheckAgentToolExecution(); err != nil {
		return err
	}
	if !s.SupportsBackgroundExecution() {
		return errors.New("background execution is unavailable")
	}
	s.backgroundActiveAt.Store(time.Now().UnixNano())
	return nil
}

func (s *Server) CheckAgentToolExecution() error {
	switch {
	case s.operationPaused.Load():
		return errors.New("the terminal session is paused")
	case s.permission.Revoked(), s.CheckPermissionExpired(time.Now()):
		return errors.New("the terminal session permission is invalid")
	default:
		return nil
	}
}

func (s *Server) setKeyBoardMode() {
	atomic.StoreInt32(&s.keyboardMode, 1)
}

func (s *Server) resetKeyboardMode() {
	atomic.StoreInt32(&s.keyboardMode, 0)
}

func (s *Server) CheckPermissionExpired(now time.Time) bool {
	return s.connOpts.authInfo.ExpireAt.IsExpired(now)
}

func (s *Server) ZmodemFileTransferEvent(zinfo *zmodem.ZFileInfo, status bool) {
	protocol := s.connOpts.authInfo.Protocol
	asset := s.connOpts.authInfo.Asset
	user := s.connOpts.authInfo.User
	switch protocol {
	case srvconn.ProtocolTELNET, srvconn.ProtocolSSH:
		operate := model.OperateDownload
		switch zinfo.Type() {
		case zmodem.TypeUpload:
			operate = model.OperateUpload
		case zmodem.TypeDownload:
			operate = model.OperateDownload
		}
		item := model.FTPLog{
			ID:         common.UUID(),
			OrgID:      asset.OrgID,
			User:       user.String(),
			Asset:      asset.String(),
			Account:    s.account.String(),
			RemoteAddr: s.UserConn.RemoteAddr(),
			Operate:    operate,
			Path:       zinfo.Filename(),
			DateStart:  common.NewUTCTime(zinfo.Time()),
			IsSuccess:  status,
			Session:    s.sessionInfo.ID,
		}
		if err := s.jmsService.CreateFileOperationLog(item); err != nil {
			logger.Errorf("Create zmodem ftp log err: %s", err)
		}
	}
}

func (s *Server) GetFilterParser() (*Parser, error) {
	var (
		enableUpload   bool
		enableDownload bool
	)
	actions := s.connOpts.authInfo.Actions
	if actions.EnableDownload() {
		enableDownload = true
	}
	if actions.EnableUpload() {
		enableUpload = true
	}
	zParser := zmodem.New()
	zParser.FileEventCallback = s.ZmodemFileTransferEvent
	protocol := s.connOpts.authInfo.Protocol
	platform := s.connOpts.authInfo.Platform
	pty := s.UserConn.Pty()
	parser := Parser{
		id:             s.ID,
		protocolType:   protocol,
		jmsService:     s.jmsService,
		cmdFilterACLs:  s.commandACLs,
		enableDownload: enableDownload,
		enableUpload:   enableUpload,
		zmodemParser:   zParser,
		i18nLang:       s.connOpts.i18nLang,
		platform:       &platform,
		agentToolGrant: s.consumeAgentToolCommandGrant,
	}
	if err := parser.initial(pty.Window.Width, pty.Window.Height); err != nil {
		return nil, err
	}
	return &parser, nil
}

func (s *Server) GetReplayRecorder() *ReplyRecorder {
	pty := s.UserConn.Pty()
	info := &ReplyInfo{
		Session:   s.sessionInfo,
		Width:     pty.Window.Width,
		Height:    pty.Window.Height,
		TimeStamp: time.Now(),
	}
	recorder, err := NewReplayRecord(s.ID, s.jmsService,
		NewReplayStorage(s.jmsService, s.terminalConf),
		info)
	if err != nil {
		logger.Error(err)
	}
	return recorder
}

func (s *Server) GetCommandRecorder() *CommandRecorder {
	return s.commandCount.NewRecorder(storage.NewCommandStorage(s.jmsService, s.terminalConf), s.isDatabaseSession())
}

func (s *Server) GenerateCommandItem(user, input, output string, item *ExecutedCommand) *model.Command {
	asset := s.connOpts.authInfo.Asset
	protocol := s.connOpts.authInfo.Protocol
	server := asset.String()
	switch protocol {
	case srvconn.ProtocolK8s:
		server = asset.Name
		if s.connOpts.k8sContainer != nil {
			server = s.connOpts.k8sContainer.K8sName(server)
		}
	}
	createdDate := item.CreatedDate
	if item.Source == model.CommandSourceAI {
		user += " - AI"
	}
	return &model.Command{
		SessionID:   s.ID,
		OrgID:       asset.OrgID,
		Server:      server,
		User:        user,
		Account:     s.account.String(),
		Input:       input,
		Output:      output,
		Timestamp:   createdDate.Unix(),
		RiskLevel:   item.RiskLevel,
		DateCreated: createdDate.UTC(),

		CmdFilterAclId: item.CmdFilterACLId,
		CmdGroupId:     item.CmdGroupId,
	}
}

func (s *Server) getAuthPasswordIfNeed() (err error) {
	var line string
	if s.account.Secret == "" {
		if guard := s.connOpts.passwordInputGuard; guard != nil {
			if guardErr := guard(); guardErr != nil {
				return &passwordInputRejectedError{err: guardErr}
			}
		}
		vt := term.NewTerminal(s.UserConn, "password: ")
		line, err = vt.ReadPassword(fmt.Sprintf("%s's password: ", s.account.String()))

		if err != nil {
			logger.Errorf("Conn[%s] get password from user err: %s", s.UserConn.ID(), err.Error())
			return err
		}
		s.account.Secret = line
		logger.Infof("Conn[%s] get password from user input", s.UserConn.ID())
	}
	return nil
}

type passwordInputRejectedError struct {
	err error
}

func (e *passwordInputRejectedError) Error() string { return e.err.Error() }
func (e *passwordInputRejectedError) Unwrap() error { return e.err }

func (s *Server) sendAuthPasswordError(err error) {
	msg := s.connOpts.getLang().T("Get auth password failed")
	var rejected *passwordInputRejectedError
	if errors.As(err, &rejected) {
		msg = rejected.Error()
	}
	utils.IgnoreErrWriteString(s.UserConn, utils.WrapperWarn(msg))
}

func (s *Server) checkRequiredAuth() error {
	lang := s.connOpts.getLang()
	protocol := s.connOpts.authInfo.Protocol
	asset := s.connOpts.authInfo.Asset
	loginAccount := s.account
	switch protocol {
	case srvconn.ProtocolK8s:
		if s.account.Secret == "" {
			msg := utils.WrapperWarn(lang.T("You get auth token failed"))
			utils.IgnoreErrWriteString(s.UserConn, msg)
			return errors.New("no auth token")
		}
	case srvconn.ProtocolTELNET, srvconn.ProtocolWinRM, srvconn.ProtocolClickHouse,
		srvconn.ProtocolMongoDB,

		srvconn.ProtocolMySQL, srvconn.ProtocolMariadb,
		srvconn.ProtocolSQLServer, srvconn.ProtocolPostgresql,
		srvconn.ProtocolRedis, srvconn.ProtocolOracle, srvconn.ProtocolDameng, srvconn.ProtocolDB2:
		if err := s.getAuthPasswordIfNeed(); err != nil {
			s.sendAuthPasswordError(err)
			return fmt.Errorf("get auth password failed: %s", err)
		}
	case srvconn.ProtocolSSH:
		if s.checkReuseSSHClient() {
			if cacheConn, ok := s.getCacheSSHConn(); ok {
				s.cacheSSHConnection = cacheConn
				return nil
			}
			logger.Debugf("Conn[%s] did not found cache ssh client(%s@%s)",
				s.UserConn.ID(), loginAccount.Name, asset.Name)
		}

		if s.account.Secret == "" {
			if err := s.getAuthPasswordIfNeed(); err != nil {
				s.sendAuthPasswordError(err)
				return err
			}
		}
	default:
		return ErrNoAuthInfo
	}
	return nil
}

const (
	linuxPlatform = "Linux"
)

func (s *Server) checkReuseSSHClient() bool {
	if config.GetConf().ReuseConnection && x11.FromContext(s.UserConn.Context()) == nil {
		platform := s.connOpts.authInfo.Platform
		protocol := s.connOpts.authInfo.Protocol
		platformMatched := strings.EqualFold(platform.Type.Value, linuxPlatform)
		protocolMatched := protocol == model.ProtocolSSH
		notSuSystemUser := s.suFromAccount == nil
		return platformMatched && protocolMatched && notSuSystemUser
	}
	return false
}

func (s *Server) getCacheSSHConn() (srvConn *srvconn.SSHConnection, ok bool) {
	lang := s.connOpts.getLang()
	asset := s.connOpts.authInfo.Asset
	user := s.connOpts.authInfo.User
	loginAccount := s.account
	key := srvconn.MakeReuseSSHClientKey(user.ID, asset.ID,
		loginAccount.ID, asset.Address, loginAccount.HashId())
	sshClient, ok := srvconn.GetClientFromCache(key)
	if !ok {
		return nil, ok
	}
	pty := s.UserConn.Pty()
	charset := s.getCharset()
	// This runs before the connecting message is shown, so a cached client
	// that no longer answers must not block here.
	timeout := time.Duration(config.GlobalConfig.SSHTimeout) * time.Second
	sess, cacheConn, err := sshClient.NewSSHConnectionTimeout(timeout, srvconn.SSHCharset(charset),
		srvconn.SSHPtyWin(srvconn.Windows{
			Width:  pty.Window.Width,
			Height: pty.Window.Height,
		}), srvconn.SSHTerm(pty.Term))
	if err != nil {
		logger.Errorf("Cache ssh client(%s) new session failed: %s", sshClient, err)
		srvconn.ReleaseClientCacheKey(key, sshClient)
		return nil, false
	}
	if s.OnSSHClient != nil {
		s.OnSSHClient(sshClient)
	}
	reuseMsg := fmt.Sprintf(lang.T("Reuse SSH connections (%s@%s) [Number of connections: %d]"),
		loginAccount.Name, asset.Address, sshClient.RefCount())
	utils.IgnoreErrWriteString(s.UserConn, reuseMsg+"\r\n")
	go func() {
		_ = sess.Wait()
		sshClient.ReleaseSession(sess)
		logger.Infof("Reuse SSH client(%s) shell connection release", sshClient)
		srvconn.ReleaseClientCacheKey(key, sshClient)
	}()
	return cacheConn, true
}

func (s *Server) createAvailableGateWay() (*domainGateway, error) {
	asset := s.connOpts.authInfo.Asset
	protocol := s.connOpts.authInfo.Protocol
	dstIP := asset.Address
	dstPort := asset.ProtocolPort(protocol)
	if protocol == srvconn.ProtocolK8s {
		dstHost, dstPort1, err := ParseUrlHostAndPort(asset.Address)
		if err != nil {
			return nil, err
		}
		dstIP = dstHost
		dstPort = dstPort1
	}
	dGateway := &domainGateway{
		dstIP:           dstIP,
		dstPort:         dstPort,
		selectedGateway: s.gateway,
	}
	return dGateway, nil
}

func (s *Server) createAvailableHTTPGateWay() *domainHTTP {
	return &domainHTTP{
		selectedGateway: s.gateway,
	}
}

// getSSHConn 获取ssh连接
func (s *Server) getK8sConConn(localTunnelAddr *net.TCPAddr) (srvConn srvconn.ServerConnection, err error) {
	namespaceValue := ""
	if k8sSettings, ok := s.connOpts.authInfo.Platform.GetProtocolSetting(srvconn.ProtocolK8s); ok {
		if v, ok := k8sSettings.Setting["namespace"]; ok {
			if s, ok := v.(string); ok {
				namespaceValue = s
			}
		}
	}
	asset := s.connOpts.authInfo.Asset
	clusterServer := asset.Address
	if localTunnelAddr != nil {
		originUrl, err1 := url.Parse(clusterServer)
		if err1 != nil {
			return nil, err1
		}
		clusterServer = ReplaceURLHostAndPort(originUrl, localIP, localTunnelAddr.Port)
	}
	if s.connOpts.k8sContainer != nil {
		return s.getContainerConn(clusterServer)
	}
	srvConn, err = srvconn.NewK8sConnection(
		srvconn.K8sToken(s.account.Secret),
		srvconn.K8sClusterServer(clusterServer),
		srvconn.K8sUsername(s.account.Username),
		srvconn.K8sSkipTls(true),
		srvconn.K8sPtyWin(srvconn.Windows{
			Width:  s.UserConn.Pty().Window.Width,
			Height: s.UserConn.Pty().Window.Height,
		}),
		srvconn.K8sExtraEnvs(map[string]string{
			"K8sName":   asset.Name,
			"Namespace": namespaceValue,
		}),
	)
	return
}

func (s *Server) getContainerConn(clusterServer string) (
	srvConn *srvconn.ContainerConnection, err error) {
	info := s.connOpts.k8sContainer
	token := s.account.Secret
	pty := s.UserConn.Pty()
	win := srvconn.Windows{
		Width:  pty.Window.Width,
		Height: pty.Window.Height,
	}
	opts := make([]srvconn.ContainerOption, 0, 5)
	opts = append(opts, srvconn.ContainerHost(clusterServer))
	opts = append(opts, srvconn.ContainerToken(token))
	opts = append(opts, srvconn.ContainerName(info.Container))
	opts = append(opts, srvconn.ContainerPodName(info.PodName))
	opts = append(opts, srvconn.ContainerNamespace(info.Namespace))
	opts = append(opts, srvconn.ContainerSkipTls(true))
	opts = append(opts, srvconn.ContainerPtyWin(win))
	srvConn, err = srvconn.NewContainerConnection(opts...)
	return
}

func (s *Server) getRedisConn(localTunnelAddr *net.TCPAddr) (srvConn *srvconn.RedisConn, err error) {
	info := s.databaseConnectionInfo(localTunnelAddr)
	opts := append(s.databaseCLIOptions(info), srvconn.SqlClusterMode(info.ClusterMode), srvconn.SqlAllowInvalidCert(info.AllowInvalidCert))
	srvConn, err = srvconn.NewRedisConnection(opts...)
	return
}

func (s *Server) getMongoDBConn(localTunnelAddr *net.TCPAddr) (srvConn *srvconn.MongoDBConn, err error) {
	info := s.databaseConnectionInfo(localTunnelAddr)
	opts := append(s.databaseCLIOptions(info),
		srvconn.SqlAllowInvalidCert(info.AllowInvalidCert),
		srvconn.SqlAuthSource(info.AuthSource),
		srvconn.SqlConnectionOptions(info.ConnectionOpts),
		srvconn.SqlProxyURL(info.ProxyURL),
	)
	srvConn, err = srvconn.NewMongoDBConnection(opts...)
	return
}

func (s *Server) getSSHKeySigner(account *model.BaseAccount) (gossh.Signer, error) {
	privateKey := []byte(account.Secret)
	signer, err := gossh.ParsePrivateKey(privateKey)
	if err == nil {
		return signer, nil
	}
	var missingPassphrase *gossh.PassphraseMissingError
	if !errors.As(err, &missingPassphrase) {
		return nil, fmt.Errorf("parse SSH private key: %w", err)
	}

	s.setKeyBoardMode()
	defer s.resetKeyboardMode()
	// Give the connecting message time to finish before displaying the passphrase prompt.
	time.Sleep(300 * time.Millisecond)
	utils.IgnoreErrWriteString(s.UserConn, "\r\n")
	vt := term.NewTerminal(s.UserConn, "")
	prompt := fmt.Sprintf(s.connOpts.getLang().T("Enter passphrase for %s: "), account.String())
	passphrase, err := vt.ReadPassword(prompt)
	if err != nil {
		return nil, fmt.Errorf("read SSH private key passphrase: %w", err)
	}
	signer, err = gossh.ParsePrivateKeyWithPassphrase(privateKey, []byte(passphrase))
	if err != nil {
		return nil, fmt.Errorf("unlock SSH private key: %w", err)
	}
	return signer, nil
}

func (s *Server) getSSHConn() (srvConn *srvconn.SSHConnection, err error) {
	loginAccount := s.account.GetBaseAccount()
	if s.suFromAccount != nil {
		loginAccount = s.suFromAccount
	}
	if loginAccount.IsSSHCertificate() {
		defer loginAccount.ClearSSHCertificateCredential()
	}
	platform := s.connOpts.authInfo.Platform
	asset := s.connOpts.authInfo.Asset
	protocol := s.connOpts.authInfo.Protocol
	user := s.connOpts.authInfo.User
	key := srvconn.MakeReuseSSHClientKey(user.ID, asset.ID,
		loginAccount.ID, asset.Address, loginAccount.HashId())
	timeout := config.GlobalConfig.SSHTimeout
	sshAuthOpts := make([]srvconn.SSHClientOption, 0, 6)
	sshAuthOpts = append(sshAuthOpts, srvconn.SSHClientUsername(loginAccount.Username))
	sshAuthOpts = append(sshAuthOpts, srvconn.SSHClientHost(asset.Address))
	sshAuthOpts = append(sshAuthOpts, srvconn.SSHClientPort(asset.ProtocolPort(protocol)))
	sshAuthOpts = append(sshAuthOpts, srvconn.SSHClientTimeout(timeout))
	var password string
	if loginAccount.IsSSHKey() {
		signer, err1 := s.getSSHKeySigner(loginAccount)
		if err1 != nil {
			return nil, err1
		}
		sshAuthOpts = append(sshAuthOpts, srvconn.SSHClientPrivateAuth(signer))
	} else if loginAccount.IsSSHCertificate() {
		signer, err1 := sshcert.NewSigner(loginAccount)
		if err1 != nil {
			return nil, err1
		}
		sshAuthOpts = append(sshAuthOpts, srvconn.SSHClientPrivateAuth(signer))
	} else {
		password = loginAccount.Secret
		if !IsMFAPlatform(&platform) {
			sshAuthOpts = append(sshAuthOpts, srvconn.SSHClientPassword(password))
		}
	}

	kb := srvconn.SSHClientKeyboardAuth(func(user, instruction string,
		questions []string, echos []bool) (answers []string, err error) {
		s.setKeyBoardMode()
		vt := term.NewTerminal(s.UserConn, "")
		utils.IgnoreErrWriteString(s.UserConn, "\r\n")
		ans := make([]string, len(questions))
		for i := range questions {
			q := questions[i]

			// Write multiline prompts directly so the line editor doesn't wrap content such as QR codes.
			prompt := q
			if lastNewline := strings.LastIndexByte(q, '\n'); lastNewline >= 0 {
				utils.IgnoreErrWriteString(s.UserConn, q[:lastNewline+1])
				prompt = q[lastNewline+1:]
			}

			vt.SetPrompt(prompt)
			logger.Debugf("Conn[%s] keyboard auth question %d", s.UserConn.ID(), i)

			if password != "" && strings.Contains(strings.ToLower(prompt), "password") {
				ans[i] = password
				// Later prompts in this or subsequent rounds may ask for a one-time password.
				password = ""
				continue
			}
			var (
				line string
				err2 error
			)
			if echos[i] {
				line, err2 = vt.ReadLine()
			} else {
				line, err2 = vt.ReadPassword(prompt)
			}
			if err2 != nil {
				logger.Errorf("Conn[%s] keyboard auth read err: %s", s.UserConn.ID(), err2)
			}
			ans[i] = line
		}
		s.resetKeyboardMode()
		return ans, nil
	})
	sshAuthOpts = append(sshAuthOpts, kb)
	// 获取网关配置
	proxyArgs := s.getGatewayProxyOptions()
	if proxyArgs != nil {
		sshAuthOpts = append(sshAuthOpts, srvconn.SSHClientProxyClient(proxyArgs...))
	}
	sshClient, err := srvconn.NewSSHClient(sshAuthOpts...)
	if err != nil {
		logger.Errorf("Get new ssh client err: %s", err)
		return nil, err
	}
	// Reverse X11 channels belong to the transport, so this client must never
	// be put in the shared SSH pool, even when reuse is disabled for lookups.
	release := func() { _ = sshClient.Close() }
	if s.x11Ctx == nil {
		srvconn.AddClientCache(key, sshClient)
		release = func() { srvconn.ReleaseClientCacheKey(key, sshClient) }
	}
	sess, err := sshClient.AcquireSession()
	if err != nil {
		release()
		logger.Errorf("SSH client(%s) start session err %s", sshClient, err)
		return nil, err
	}
	if s.x11Ctx != nil {
		s.x11Replay = s.GetReplayRecorder()
		err = s.x11Replay.ForwardX11(s.x11Ctx, sshClient.Client, sess, func(active bool) error {
			if err := s.x11Ctx.Err(); err != nil {
				return err
			}
			if err := s.CheckAgentToolExecution(); err != nil {
				return err
			}
			if active {
				s.backgroundActiveAt.Store(time.Now().UnixNano())
			}
			return nil
		})
		if err != nil {
			logger.Warnf("Session %s: X11 forwarding unavailable: %v", s.ID, err)
			// Web clients negotiate automatically, even for assets without X11.
			if s.UserConn.LoginFrom() != string(model.LoginFromWeb) {
				utils.IgnoreErrWriteString(s.UserConn, "X11 forwarding unavailable.\r\n")
			}
		}
	}

	pty := s.UserConn.Pty()
	charset := s.getCharset()
	sshConnectOpts := make([]srvconn.SSHOption, 0, 6)
	sshConnectOpts = append(sshConnectOpts, srvconn.SSHCharset(charset))
	sshConnectOpts = append(sshConnectOpts, srvconn.SSHTerm(pty.Term))
	sshConnectOpts = append(sshConnectOpts, srvconn.SSHPtyWin(srvconn.Windows{
		Width:  pty.Window.Width,
		Height: pty.Window.Height,
	}))

	if s.suFromAccount != nil {
		/*
			suFromAccount 是 switch user
			account 是最终 su 的登录用户
		*/
		suUsername := s.account.Username
		sudoType := srvconn.SuMethodSu
		if platform.SuMethod != nil {
			sudoType = srvconn.NewSuMethodType(platform.SuMethod.Value)
		}
		suPassword := s.account.Secret
		if sudoType.IsSudo() {
			// sudo authenticates the invoking user by default.
			suPassword = s.suFromAccount.Secret
		}
		cfg := srvconn.SuConfig{
			MethodType:   sudoType,
			SudoUsername: suUsername,
			SudoPassword: suPassword,
		}
		sshConnectOpts = append(sshConnectOpts, srvconn.SSHSudoConfig(&cfg))
	}
	sshConn, err := srvconn.NewSSHConnection(sess, sshConnectOpts...)
	if err != nil {
		_ = sess.Close()
		sshClient.ReleaseSession(sess)
		release()
		return nil, err
	}
	if s.OnSSHClient != nil {
		s.OnSSHClient(sshClient)
	}
	if s.suFromAccount != nil {
		lang := s.connOpts.getLang()
		msg := fmt.Sprintf(lang.T("Switched to %s"), s.account)
		utils.IgnoreErrWriteString(s.UserConn, "\r\n")
		utils.IgnoreErrWriteString(s.UserConn, msg)
		_, _ = sshConn.Write([]byte("\r"))
		logger.Infof("Conn[%s]: su login from %s to %s", s.UserConn.ID(),
			loginAccount, s.account)
	}
	go func() {
		_ = sess.Wait()
		sshClient.ReleaseSession(sess)
		logger.Infof("SSH client(%s) shell connection release", sshClient)
		release()
	}()
	return sshConn, nil
}

func (s *Server) getTelnetConn() (srvconn.ServerConnection, error) {
	loginAccount := s.account.GetBaseAccount()
	if s.suFromAccount != nil {
		loginAccount = s.suFromAccount
	}
	telnetOpts := make([]srvconn.TelnetOption, 0, 8)
	timeout := config.GlobalConfig.SSHTimeout
	pty := s.UserConn.Pty()
	protocol := s.connOpts.authInfo.Protocol
	asset := s.connOpts.authInfo.Asset
	platform := s.connOpts.authInfo.Platform

	usernamePrompt := ""
	passwordPrompt := ""
	successPrompt := ""
	if platformProtocol, ok := platform.GetProtocolSetting(protocol); ok {
		protocolSetting := platformProtocol.GetSetting()
		usernamePrompt = strings.TrimSpace(protocolSetting.TelnetUsernamePrompt)
		passwordPrompt = strings.TrimSpace(protocolSetting.TelnetPasswordPrompt)
		successPrompt = strings.TrimSpace(protocolSetting.TelnetSuccessPrompt)
	}

	if usernamePrompt != "" {
		usernamePattern, err1 := regexp.Compile(usernamePrompt)
		if err1 != nil {
			logger.Errorf("Conn[%s] telnet username regex %s compile err: %s",
				s.UserConn.ID(), usernamePrompt, err1)
			return nil, err1
		}
		telnetOpts = append(telnetOpts, srvconn.TelnetCustomUsernamePattern(usernamePattern))
	}
	if passwordPrompt != "" {
		passwordPattern, err1 := regexp.Compile(passwordPrompt)
		if err1 != nil {
			logger.Errorf("Conn[%s] telnet password regex %s compile err: %s",
				s.UserConn.ID(), passwordPrompt, err1)
			return nil, err1
		}
		telnetOpts = append(telnetOpts, srvconn.TelnetCustomPasswordPattern(passwordPattern))
	}
	if successPrompt != "" {
		successPattern, err1 := regexp.Compile(successPrompt)
		if err1 != nil {
			logger.Errorf("Conn[%s] telnet success regex %s compile err: %s",
				s.UserConn.ID(), successPrompt, err1)
			return nil, err1
		}
		telnetOpts = append(telnetOpts, srvconn.TelnetCustomSuccessPattern(successPattern))
	}

	telnetOpts = append(telnetOpts, srvconn.TelnetHost(asset.Address))
	telnetOpts = append(telnetOpts, srvconn.TelnetPort(asset.ProtocolPort(protocol)))
	telnetOpts = append(telnetOpts, srvconn.TelnetUsername(loginAccount.Username))
	telnetOpts = append(telnetOpts, srvconn.TelnetUPassword(loginAccount.Secret))
	telnetOpts = append(telnetOpts, srvconn.TelnetUTimeout(timeout))
	telnetOpts = append(telnetOpts, srvconn.TelnetPtyWin(srvconn.Windows{
		Width:  pty.Window.Width,
		Height: pty.Window.Height,
	}))
	charset := s.getCharset()
	telnetOpts = append(telnetOpts, srvconn.TelnetCharset(charset))
	// 获取网关配置
	proxyArgs := s.getGatewayProxyOptions()
	if proxyArgs != nil {
		telnetOpts = append(telnetOpts, srvconn.TelnetProxyOptions(proxyArgs))
	}
	if s.suFromAccount != nil {
		suUsername := s.account.Username
		sudoType := srvconn.SuMethodSu
		if platform.SuMethod != nil {
			sudoType = srvconn.NewSuMethodType(platform.SuMethod.Value)
		}
		suPassword := s.account.Secret
		if sudoType.IsSudo() {
			// sudo authenticates the invoking user by default.
			suPassword = s.suFromAccount.Secret
		}
		cfg := srvconn.SuConfig{
			MethodType:   sudoType,
			SudoUsername: suUsername,
			SudoPassword: suPassword,
		}
		telnetOpts = append(telnetOpts, srvconn.TelnetSuConfig(&cfg))
	}
	tcon, err := srvconn.NewTelnetConnection(telnetOpts...)
	if err != nil {
		return nil, err
	}
	if s.suFromAccount != nil {
		lang := s.connOpts.getLang()
		msg := fmt.Sprintf(lang.T("Switched to %s"), s.account)
		utils.IgnoreErrWriteString(s.UserConn, "\r\n")
		utils.IgnoreErrWriteString(s.UserConn, msg)
		_, _ = tcon.Write([]byte("\r"))
		logger.Infof("Conn[%s]: su login from %s to %s", s.UserConn.ID(),
			loginAccount, s.account)
	}
	return tcon, nil
}

func (s *Server) getGatewayProxyOptions() []srvconn.SSHClientOptions {
	// 仅有一个网关的情况
	if s.gateway != nil {
		timeout := config.GlobalConfig.SSHTimeout
		port := s.gateway.Protocols.GetProtocolPort(model.ProtocolSSH)
		loginAccount := s.gateway.Account
		proxyArg := srvconn.SSHClientOptions{
			Host:     s.gateway.Address,
			Port:     strconv.Itoa(port),
			Username: s.gateway.Account.Username,
			Timeout:  timeout,
		}
		if loginAccount.IsSSHKey() {
			proxyArg.PrivateKey = s.gateway.Account.Secret
		} else {
			proxyArg.Password = s.gateway.Account.Secret
		}
		return []srvconn.SSHClientOptions{proxyArg}
	}
	return nil
}

func (s *Server) getServerConn(proxyAddr *net.TCPAddr) (srvconn.ServerConnection, error) {
	if s.cacheSSHConnection != nil {
		return s.cacheSSHConnection, nil
	}
	done := make(chan struct{})
	var progress sync.WaitGroup
	progress.Go(func() { s.sendConnectingMsg(done) })
	defer func() {
		close(done)
		progress.Wait()
		utils.IgnoreErrWriteString(s.UserConn, "\r\n")
	}()
	protocol := s.connOpts.authInfo.Protocol
	switch protocol {
	case srvconn.ProtocolSSH:
		return s.getSSHConn()
	case srvconn.ProtocolTELNET:
		return s.getTelnetConn()
	case srvconn.ProtocolWinRM:
		return s.getWinRMConn(proxyAddr)
	case srvconn.ProtocolK8s:
		return s.getK8sConConn(proxyAddr)
	case srvconn.ProtocolRedis:
		return s.getRedisConn(proxyAddr)
	case srvconn.ProtocolMongoDB:
		return s.getMongoDBConn(proxyAddr)
	case srvconn.ProtocolMySQL,
		srvconn.ProtocolMariadb,
		srvconn.ProtocolPostgresql,
		srvconn.ProtocolSQLServer,
		srvconn.ProtocolClickHouse,
		srvconn.ProtocolOracle,
		srvconn.ProtocolDameng,
		srvconn.ProtocolDB2:
		return s.getUSQLConn(proxyAddr)
	default:
		return nil, ErrUnMatchProtocol
	}
}

func (s *Server) sendConnectingMsg(done chan struct{}) {
	delay := 0.0
	maxDelay := 5 * 60.0 // 最多执行五分钟
	msg := fmt.Sprintf("%s  %.1fs", s.connOpts.ConnectMsg(), delay)
	utils.IgnoreErrWriteString(s.UserConn, msg)
	previousDelay := fmt.Sprintf("%.1fs", delay)
	var activeFlag bool
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for delay < maxDelay {
		select {
		case <-done:
			return
		case <-ticker.C:
			delay += 0.1
			if s.IsKeyboardMode() {
				activeFlag = true
				break
			}
			if activeFlag {
				utils.IgnoreErrWriteString(s.UserConn, utils.CharClear)
				msg = fmt.Sprintf("%s  %.1fs", s.connOpts.ConnectMsg(), delay)
				utils.IgnoreErrWriteString(s.UserConn, msg)
				previousDelay = fmt.Sprintf("%.1fs", delay)
				activeFlag = false
				break
			}
			delayS := fmt.Sprintf("%.1fs", delay)
			data := strings.Repeat("\x08", len(previousDelay)) + delayS
			utils.IgnoreErrWriteString(s.UserConn, data)
			previousDelay = delayS
		}
	}
}

func (s *Server) getCharset() string {
	platform := s.connOpts.authInfo.Platform
	tokenConnOpts := s.connOpts.authInfo.ConnectOptions
	charset := platform.Charset.Value
	if tokenConnOpts.Charset != nil {
		useCharset := strings.ToLower(*tokenConnOpts.Charset)
		logger.Debugf("Conn[%s] set charset %s", s.UserConn.ID(), useCharset)
		switch useCharset {
		case "utf-8", "utf8":
			charset = common.UTF8
		case "gbk":
			charset = common.GBK
		case "gb2312":
			charset = common.GB2312
		case "ios-8859-1", "ascii":
			charset = common.ISOLatin1
		default:
		}
	}
	return charset
}

func (s *Server) Proxy() {
	s.SessionEndReason = model.ReasonErrConnectFailed
	defer s.connOpts.authInfo.ClearSSHCertificateCredential()
	if err := s.checkRequiredAuth(); err != nil {
		s.ConnectionError = err
		logger.Errorf("Conn[%s]: check basic auth failed: %s", s.UserConn.ID(), err)
		return
	}
	defer func() {
		if s.cacheSSHConnection != nil {
			_ = s.cacheSSHConnection.Close()
		}
	}()
	lang := s.connOpts.getLang()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if user := s.UserConn.Context(); x11.FromContext(user) != nil {
		// The SSH channel and the administrator can each end forwarding.
		var stop context.CancelFunc
		s.x11Ctx, stop = context.WithCancel(user)
		defer stop()
		context.AfterFunc(ctx, stop)
	}
	maxIdleTime := s.terminalConf.MaxIdleTime
	maxSessionTime := time.Now().Add(time.Duration(s.terminalConf.MaxSessionTime) * time.Hour)
	sw := SwitchSession{
		ID:            s.ID,
		MaxIdleTime:   maxIdleTime,
		keepAliveTime: 60,
		ctx:           ctx,
		cancel:        cancel,
		p:             s,
		notifyMsgChan: make(chan *exchange.RoomMessage, 1),

		MaxSessionTime: maxSessionTime,
	}
	if err := s.CreateSessionCallback(); err != nil {
		s.ConnectionError = err
		msg := fmt.Sprintf("%s: %s", lang.T("Connect with api server failed"), err)
		msg = utils.WrapperWarn(msg)
		utils.IgnoreErrWriteString(s.UserConn, msg)
		s.ConnectionErrorShown = true
		logger.Errorf("Conn[%s] submit session %s to core server err: %s %s",
			s.UserConn.ID(), s.ID, msg, err)
		return
	}
	defer func() {
		if err := s.DisConnectedCallback(); err != nil {
			logger.Errorf("Conn[%s] update session %s err: %+v", s.UserConn.ID(), s.ID, err)
		}
	}()
	defer s.CloseBackgroundRecorder()
	if err := session.BindConnection(s.jmsService, s.sessionInfo.ID, s.connOpts.authInfo, func(err error) {
		logger.Errorf("Conn[%s] create session %s ticket relation failed: %s", s.UserConn.ID(), s.ID, err)
	}); err != nil {
		logger.Errorf("Conn[%s] join face monitor err: %s", s.UserConn.ID(), err)
		s.ConnectionError = err
		s.sendConnectErrorMsg(err)
		if callbackErr := s.ConnectedFailedCallback(err); callbackErr != nil {
			logger.Errorf("Conn[%s] update failed face monitor session err: %s", s.UserConn.ID(), callbackErr)
		}
		return
	}

	traceSession := session.NewSession(sw.p.sessionInfo, func(task *model.TerminalTask) error {
		switch task.Name {
		case model.TaskKillSession:
			sw.Terminate(task.Kwargs.TerminatedBy)
		case model.TaskLockSession:
			sw.PauseOperation(task.Kwargs.CreatedByUser)
		case model.TaskUnlockSession:
			sw.ResumeOperation(task.Kwargs.CreatedByUser)
		case model.TaskPermExpired:
			sw.PermBecomeExpired(task.Name, task.Args)
		case model.TaskPermValid:
			sw.PermBecomeValid(task.Name, task.Args)
		default:
			return fmt.Errorf("ssh session unknown task %s", task.Name)
		}
		return nil
	})
	traceSession.CommandAmount = s.commandCount.Amount
	session.AddSession(traceSession)
	defer session.RemoveSession(traceSession)
	var proxyAddr *net.TCPAddr
	if s.gateway != nil {
		protocol := s.connOpts.authInfo.Protocol
		switch protocol {
		case srvconn.ProtocolSSH, srvconn.ProtocolTELNET:
			// ssh 和 telnet 协议不需要本地启动代理
		case srvconn.ProtocolMongoDB:
			dHTTP := s.createAvailableHTTPGateWay()
			err := dHTTP.Start()
			if err != nil {
				s.ConnectionError = err
				msg := lang.T("Start domain gateway failed %s")
				msg = fmt.Sprintf(msg, err)
				utils.IgnoreErrWriteString(s.UserConn, utils.WrapperWarn(msg))
				s.ConnectionErrorShown = true
				logger.Error(msg)
				return
			}
			defer dHTTP.Stop()
			proxyAddr = dHTTP.GetListenAddr()
		default:
			dGateway, err := s.createAvailableGateWay()
			if err != nil {
				s.ConnectionError = err
				msg := lang.T("Start domain gateway failed %s")
				msg = fmt.Sprintf(msg, err)
				utils.IgnoreErrWriteString(s.UserConn, utils.WrapperWarn(msg))
				s.ConnectionErrorShown = true
				logger.Error(msg)
				return
			}
			err = dGateway.Start()
			if err != nil {
				s.ConnectionError = err
				msg := lang.T("Start domain gateway failed %s")
				msg = fmt.Sprintf(msg, err)
				utils.IgnoreErrWriteString(s.UserConn, utils.WrapperWarn(msg))
				s.ConnectionErrorShown = true
				logger.Error(msg)
				return
			}
			defer dGateway.Stop()
			proxyAddr = dGateway.GetListenAddr()
		}
	}
	srvCon, err := s.getServerConn(proxyAddr)
	if s.x11Replay != nil {
		defer s.x11Replay.End()
	}
	if err != nil {
		s.ConnectionError = err
		logger.Error(err)
		s.sendConnectErrorMsg(err)
		if err2 := s.ConnectedFailedCallback(err); err2 != nil {
			logger.Errorf("Conn[%s] update session err: %s", s.UserConn.ID(), err2)
		}
		errLog := model.SessionLifecycleLog{Reason: err.Error()}
		if err1 := s.jmsService.RecordSessionLifecycleLog(s.sessionInfo.ID, model.AssetConnectFinished,
			errLog); err1 != nil {
			logger.Errorf("Conn[%s] record session activity log err: %s", s.UserConn.ID(), err1)
		}
		return
	}
	defer srvCon.Close()
	if err1 := s.jmsService.RecordSessionLifecycleLog(s.sessionInfo.ID, model.AssetConnectSuccess,
		model.EmptyLifecycleLog); err1 != nil {
		logger.Errorf("Conn[%s] record session activity log err: %s", s.UserConn.ID(), err1)
	}

	logger.Infof("Conn[%s] create session %s success", s.UserConn.ID(), s.ID)
	if s.OnSessionInfo != nil {
		actions := s.connOpts.authInfo.Actions
		tokenConnOpts := s.connOpts.authInfo.ConnectOptions
		ctrlCAsCtrlZ := false
		isK8s := s.connOpts.authInfo.Protocol == srvconn.ProtocolK8s
		isNotPod := s.connOpts.k8sContainer == nil
		if isK8s && isNotPod {
			ctrlCAsCtrlZ = true
		}
		perm := actions.Permission()
		info := SessionInfo{
			Session:         s.sessionInfo,
			Perms:           &perm,
			ClipboardPolicy: s.connOpts.authInfo.ClipboardPolicy,

			BackspaceAsCtrlH: tokenConnOpts.BackspaceAsCtrlH,
			CtrlCAsCtrlZ:     ctrlCAsCtrlZ,
			ThemeName:        tokenConnOpts.TerminalThemeName,
		}
		go s.OnSessionInfo(&info)
	}
	utils.IgnoreErrWriteWindowTitle(s.UserConn, s.connOpts.TerminalTitle())
	if err = sw.Bridge(s.UserConn, srvCon); err != nil {
		logger.Error(err)
	}
}

func (s *Server) sendConnectErrorMsg(err error) {
	readable := s.ConvertErrorToReadableMsg(err)
	if detail := err.Error(); detail != readable {
		readable += ": " + detail
	}
	msg := fmt.Sprintf("%s: %s", s.connOpts.getLang().T("Connection failed"), readable)

	utils.IgnoreErrWriteString(s.UserConn, utils.WrapperWarn(msg))
	s.ConnectionErrorShown = true
	logger.Error(msg)

	protocol := s.connOpts.authInfo.Protocol
	credentialType := "password"

	if protocol == srvconn.ProtocolK8s {
		credentialType = "k8s_token"
	} else if s.account.IsSSHKey() {
		credentialType = "ssh_key"
	}

	credentialPresent := s.account.Secret != ""
	summary := fmt.Sprintf(
		"Conn[%s] authentication credential summary: type=%s present=%t",
		s.UserConn.ID(), credentialType, credentialPresent,
	)

	if credentialType == "ssh_key" && credentialPresent {
		if signer, parseErr := gossh.ParsePrivateKey([]byte(s.account.Secret)); parseErr == nil {
			summary += fmt.Sprintf(
				" fingerprint=%s",
				gossh.FingerprintSHA256(signer.PublicKey()),
			)
		}
	}

	logger.Error(summary)
}

func ParseUrlHostAndPort(clusterAddr string) (host string, port int, err error) {
	clusterUrl, err := url.Parse(clusterAddr)
	if err != nil {
		return "", 0, err
	}
	if clusterUrl.Scheme == "" {
		return "", 0, fmt.Errorf("invalid cluster address %q: empty scheme", clusterAddr)
	}
	dstHost := clusterUrl.Hostname()
	if dstHost == "" {
		return "", 0, fmt.Errorf("invalid cluster address %q: empty host", clusterAddr)
	}
	if strings.HasSuffix(clusterUrl.Host, ":") {
		return "", 0, fmt.Errorf("%w: empty port", ErrInvalidPort)
	}
	if rawPort := clusterUrl.Port(); rawPort != "" {
		dstPort, err := strconv.Atoi(rawPort)
		if err != nil || dstPort <= 0 || dstPort > 65535 {
			return "", 0, fmt.Errorf("%w: %s", ErrInvalidPort, rawPort)
		}
		return dstHost, dstPort, nil
	}
	if strings.EqualFold(clusterUrl.Scheme, "https") {
		return dstHost, 443, nil
	}
	return dstHost, 80, nil
}

var ErrInvalidPort = errors.New("invalid port")
