package agentexec

import (
	"container/list"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jumpserver/koko/internal/assetexec"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/session"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	gossh "golang.org/x/crypto/ssh"
)

const agentLoginFrom = "AG"

type Options struct {
	Directory       string
	MaxSessions     int
	MaxPending      int
	MaxRunning      int
	QueueTimeout    time.Duration
	MaxRequests     int
	ControlRequests int
	MaxOutputBytes  int64
	MaxFileBytes    int64
	MaxStagedFiles  int
	JournalBytes    int64
	IdleTimeout     time.Duration
}

func (o *Options) defaults() {
	if o.MaxPending == 0 {
		o.MaxPending = config.DefaultMCPMaxPending
	}
	if o.MaxRunning == 0 {
		o.MaxRunning = config.DefaultMCPMaxRunning
	}
	if o.QueueTimeout == 0 {
		o.QueueTimeout = time.Duration(config.DefaultMCPQueueTimeout) * time.Second
	}
	if o.MaxRequests == 0 {
		o.MaxRequests = config.DefaultMCPMaxRequests
	}
	if o.ControlRequests == 0 {
		o.ControlRequests = config.DefaultMCPControlRequests
	}
	if o.MaxOutputBytes <= 0 {
		o.MaxOutputBytes = 8 << 20
	}
	if o.MaxFileBytes <= 0 {
		o.MaxFileBytes = 100 << 20
	}
	if o.MaxStagedFiles == 0 {
		o.MaxStagedFiles = config.DefaultMCPMaxStagedFiles
	}
	if o.JournalBytes <= 0 {
		o.JournalBytes = int64(config.DefaultMCPJournalMaxSize) << 20
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = 15 * time.Minute
	}
}

type liveSession struct {
	mu            sync.Mutex
	info          Session
	owner         string
	connection    *assetexec.Connection
	lastUsed      time.Time
	active        int
	closing       bool
	closingNow    bool
	key           string
	connectCancel context.CancelFunc
	gate          chan struct{}
	element       *list.Element
}

type Runtime struct {
	core             Core
	jms              *service.JMService
	journal          *Journal
	opts             Options
	ctx              context.Context
	cancel           context.CancelFunc
	mu               sync.Mutex
	sessions         map[string]*liveSession
	sessionOrder     list.List
	idleNext         *list.Element
	authorityNext    *list.Element
	jobs             map[string]context.CancelFunc
	running          chan struct{}
	httpOnce         sync.Once
	httpRequests     chan struct{}
	controlRequests  chan struct{}
	wg               sync.WaitGroup
	flushMu          sync.Mutex
	closing          bool
	storageErr       error
	lastAuditFailure time.Time
}

func New(core Core, jms *service.JMService, options Options) (*Runtime, error) {
	options.defaults()
	if core == nil || jms == nil || options.Directory == "" {
		return nil, errors.New("agent runtime dependencies are required")
	}
	if options.MaxSessions < 0 || options.MaxPending < 1 || options.MaxRunning < 1 || options.QueueTimeout < 0 || options.MaxRequests < 1 || options.ControlRequests < 1 || options.MaxStagedFiles < 1 {
		return nil, errors.New("agent session limit must be non-negative; other capacities and queue timeout must be positive")
	}
	if options.MaxOutputBytes > 8<<20 || options.MaxFileBytes > 100<<20 {
		return nil, errors.New("agent capacity exceeds supported single-node limits")
	}
	journal, err := OpenJournal(options.Directory, options.JournalBytes)
	if err != nil {
		return nil, err
	}
	if err = journal.Recover(); err != nil {
		_ = journal.Close()
		return nil, err
	}
	if err = os.MkdirAll(filepath.Join(options.Directory, "files"), 0700); err != nil {
		_ = journal.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runtime{core: core, jms: jms, journal: journal, opts: options, ctx: ctx, cancel: cancel,
		sessions: make(map[string]*liveSession), jobs: make(map[string]context.CancelFunc), running: make(chan struct{}, options.MaxRunning)}
	r.wg.Add(1)
	go r.maintain()
	return r, nil
}

func owner(p Principal) string { return p.UserID + ":" + p.ClientID }

func (r *Runtime) available() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing {
		return errors.New("execution service is shutting down")
	}
	if r.storageErr != nil {
		return errors.New("audit persistence failed; new operations are disabled")
	}
	return nil
}

func (r *Runtime) finish(id, state string, result map[string]any) {
	if err := r.journal.Append(id, state, result); err != nil {
		// A concurrent Core cancellation may already have supplied the final
		// state. Never replace that state or falsely acknowledge a disk failure.
		if rec, readErr := r.journal.Action(id); readErr == nil && terminalState(rec.Action.Status) {
			return
		}
		r.mu.Lock()
		r.storageErr = err
		r.mu.Unlock()
		logger.Errorf("Agent audit persistence failed for action %s: %v", id, err)
	}
}

func (r *Runtime) Introspect(ctx context.Context, token, resource string) (p Principal, err error) {
	err = r.core.Call(ctx, "introspect/", map[string]any{
		"access_token": token, "resource": resource,
		"capabilities": map[string]any{"version": 1, "protocols": assetexec.ProtocolModes()},
	}, &p)
	if err == nil && (p.ContextToken == "" || p.UserID == "" || p.ClientID == "" || p.Resource != resource || !p.AllOrganizations) {
		err = errors.New("authorization service returned an invalid identity")
	}
	return
}

func (r *Runtime) Search(ctx context.Context, p Principal, query, assetID string, offset, limit, accountOffset int) (map[string]any, error) {
	if limit < 1 || limit > 100 || offset < 0 || offset > 100000 || len(query) > 128 || accountOffset < 0 || accountOffset > 100000 || (assetID != "" && !identifier.MatchString(assetID)) {
		return nil, errors.New("invalid asset search bounds")
	}
	var result map[string]any
	request := map[string]any{"context_token": p.ContextToken, "search": query, "offset": offset, "limit": limit, "account_offset": accountOffset}
	if assetID != "" {
		request["asset_id"] = assetID
	}
	err := r.core.Call(ctx, "assets/", request, &result)
	return result, err
}

func (r *Runtime) Connect(ctx context.Context, p Principal, asset, account, protocol, key, remoteAddr string) (map[string]any, error) {
	if err := r.available(); err != nil {
		return nil, err
	}
	if !identifier.MatchString(asset) || account == "" || len(account) > 256 || !identifier.MatchString(key) {
		return nil, errors.New("asset, account and a stable idempotency_key are required")
	}
	if assetexec.ProtocolMode(protocol) == "" {
		return nil, errors.New("unsupported agent protocol")
	}
	r.mu.Lock()
	full := r.opts.MaxSessions > 0 && len(r.sessions) >= r.opts.MaxSessions
	if full {
		for _, existing := range r.sessions {
			if existing.key == key && existing.owner == owner(p) {
				full = false
				break
			}
		}
	}
	r.mu.Unlock()
	if full {
		return nil, capacityError("asset session capacity reached")
	}
	var info Session
	err := r.core.Call(ctx, "sessions/", map[string]any{"context_token": p.ContextToken, "asset_id": asset, "account": account,
		"protocol": protocol, "idempotency_key": key, "remote_addr": remoteAddr}, &info)
	if err != nil {
		return nil, err
	}
	if !identifier.MatchString(info.ID) || info.SessionToken == "" || !identifier.MatchString(info.ActionID) {
		return nil, &CoreError{Status: http.StatusBadGateway, Operation: "sessions/"}
	}
	info.Protocol = protocol
	info.AuthorizationStatus = info.Status
	r.mu.Lock()
	if existing := r.sessions[info.ID]; existing != nil {
		r.mu.Unlock()
		existing.mu.Lock()
		defer existing.mu.Unlock()
		if existing.owner != owner(p) {
			return nil, errors.New("session does not belong to this authorization")
		}
		existing.lastUsed = time.Now()
		existing.info.Capabilities = executionCapabilities(info.Capabilities, existing.connection)
		existing.info.updateAuthorization(info)
		return r.publicSession(existing.info), nil
	}
	// A durable operation is never opened again after its process-local
	// transport is lost, including a retry following a node restart.
	if prior, readErr := r.journal.Action(info.ActionID); readErr == nil {
		r.mu.Unlock()
		result := r.publicSession(info)
		result["status"] = "context_lost"
		result["connection_status"], result["next_step"] = "context_lost", "create_session"
		result["last_connection_status"] = prior.Action.Status
		delete(result, "poll_after_ms")
		result["error"] = "connection context is unavailable; use a new idempotency key to establish a new session"
		return result, nil
	} else if !errors.Is(readErr, os.ErrNotExist) {
		r.mu.Unlock()
		return nil, readErr
	}
	if (r.opts.MaxSessions > 0 && len(r.sessions) >= r.opts.MaxSessions) || r.closing {
		r.mu.Unlock()
		if saveErr := r.journal.PutAction(Action{ID: info.ActionID, ActionID: info.ActionID, SessionID: info.ID, Kind: "connect_asset", Status: "accepted"}, info.SessionToken); saveErr == nil {
			_ = r.journal.SaveSession(info)
			r.finish(info.ActionID, "rejected", map[string]any{"error": "asset session capacity reached"})
		}
		return nil, capacityError("asset session capacity reached")
	}
	connectCtx, connectCancel := context.WithTimeout(r.ctx, 10*time.Minute)
	s := &liveSession{info: info, owner: owner(p), key: key, lastUsed: time.Now(), active: 1, gate: make(chan struct{}, 1), connectCancel: connectCancel}
	r.addSessionLocked(s)
	r.wg.Add(1)
	r.mu.Unlock()
	if err = r.journal.SaveSession(info); err != nil {
		connectCancel()
		r.removeSession(info.ID)
		r.wg.Done()
		return nil, err
	}
	action := Action{ID: info.ActionID, ActionID: info.ActionID, SessionID: info.ID, Kind: "connect_asset", Status: "accepted"}
	if err = r.journal.PutAction(action, info.SessionToken); err != nil {
		connectCancel()
		r.removeSession(info.ID)
		r.wg.Done()
		return nil, err
	}
	go func() {
		defer r.wg.Done()
		defer connectCancel()
		defer func() { s.mu.Lock(); s.active--; s.mu.Unlock() }()
		r.openSession(connectCtx, s, remoteAddr)
	}()
	return r.publicSession(info), nil
}

func (s *Session) updateAuthorization(checked Session) {
	s.AuthorizationStatus = checked.Status
	s.RequiresTerminal = checked.RequiresTerminal
	s.AuthorizationURL = checked.AuthorizationURL
	s.TicketURL = checked.TicketURL
}

func (r *Runtime) publicSession(s Session) map[string]any {
	result := map[string]any{"session_id": s.ID, "action_id": s.ActionID, "status": s.Status}
	authorization := s.AuthorizationStatus
	if authorization == "" {
		authorization = s.Status
		if authorization == "active" {
			authorization = "ready"
		}
	}
	result["authorization_status"] = authorization
	result["connection_status"], result["next_step"] = "opening", "poll_connection"
	result["poll_after_ms"] = 1000
	if s.Status == "active" {
		result["connection_status"], result["next_step"] = "ready", "submit_operation"
	} else if s.Status == "awaiting_approval" {
		result["next_step"] = connectionApprovalStep(s.AuthorizationURL, s.TicketURL, "poll_connection")
	} else if s.Status == "failed" || s.Status == "context_lost" || s.Status == "closed" {
		result["connection_status"], result["next_step"] = s.Status, "create_session"
	}
	if !s.ExpiresAt.IsZero() {
		result["expires_at"] = s.ExpiresAt
	}
	result["idle_timeout_seconds"] = int(r.opts.IdleTimeout.Seconds())
	result["capabilities"] = s.Capabilities
	result["limits"] = map[string]any{"command_bytes": 4096, "text_file_bytes": 64 << 10,
		"transfer_bytes": r.maxTransferBytes(), "timeout_seconds": 600, "directory_page_entries": 200}
	if s.Protocol != "" {
		result["protocol"] = s.Protocol
	}
	if s.Protocol == "sftp" {
		result["path_scope"] = "virtual SFTP root /; SSH paths may differ"
	}
	if s.RequiresTerminal {
		result["requires_terminal"] = true
		result["next_step"] = "open_terminal"
	}
	if result["next_step"] != "poll_connection" {
		delete(result, "poll_after_ms")
	}
	if s.AuthorizationURL != "" {
		result["authorization_url"] = s.AuthorizationURL
	}
	if s.TicketURL != "" {
		result["ticket_url"] = s.TicketURL
	}
	return result
}

// Caller holds r.mu; the index permits bounded maintenance without sorting or
// copying every live session when the configured session count is unlimited.
func (r *Runtime) addSessionLocked(s *liveSession) {
	r.sessions[s.info.ID] = s
	s.element = r.sessionOrder.PushBack(s)
}

func (r *Runtime) nextSession(next **list.Element) *liveSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	if *next == nil {
		*next = r.sessionOrder.Front()
	}
	current := *next
	if current == nil {
		return nil
	}
	*next = current.Next()
	if *next == nil {
		*next = r.sessionOrder.Front()
	}
	return current.Value.(*liveSession)
}

func (r *Runtime) removeSession(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[id]; s != nil && s.element != nil {
		next := s.element.Next()
		if next == nil {
			next = r.sessionOrder.Front()
		}
		if next == s.element {
			next = nil
		}
		if r.idleNext == s.element {
			r.idleNext = next
		}
		if r.authorityNext == s.element {
			r.authorityNext = next
		}
		r.sessionOrder.Remove(s.element)
		s.element = nil
	}
	delete(r.sessions, id)
}

func (r *Runtime) sessionCall(ctx context.Context, s Session, operation string, extra map[string]any, result any) error {
	path, err := operationPath("sessions", s.ID, operation)
	if err != nil {
		return err
	}
	if extra == nil {
		extra = map[string]any{}
	}
	extra["session_token"] = s.SessionToken
	return r.core.Call(ctx, path, extra, result)
}

func (r *Runtime) checkOpeningSession(ctx context.Context, info Session) (Session, error) {
	return checkApproval(ctx, info.Status == "awaiting_approval", func() (Session, error) {
		var checked Session
		err := r.sessionCall(ctx, info, "check", nil, &checked)
		return checked, err
	})
}

// Only retry approval checks. Credential release and dispatch claims must never be replayed.
func checkApproval[T any](ctx context.Context, retryTransient bool, check func() (T, error)) (T, error) {
	const maxRetries = 3
	var zero T
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		checked, err := check()
		if err == nil {
			return checked, nil
		}
		var failure *CoreError
		if !retryTransient || attempt == maxRetries || !errors.As(err, &failure) {
			return zero, err
		}
		switch failure.Status {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			delay := max(time.Second<<attempt, time.Duration(failure.RetryAfterMS)*time.Millisecond)
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-time.After(delay):
			}
		default:
			return zero, err
		}
	}
}

func (r *Runtime) openSession(ctx context.Context, s *liveSession, remoteAddr string) {
	s.mu.Lock()
	info := s.info
	s.mu.Unlock()
	fail := func(err error) {
		r.finish(info.ActionID, "failed", map[string]any{"error": err.Error()})
		s.mu.Lock()
		s.info.Status = "failed"
		// Keep the bounded logical session available for a human handoff even
		// when this adapter cannot establish an automatic connection.
		s.lastUsed = time.Now()
		s.mu.Unlock()
	}
	for {
		checked, err := r.checkOpeningSession(ctx, info)
		if err != nil {
			fail(err)
			return
		}
		s.mu.Lock()
		s.info.updateAuthorization(checked)
		s.mu.Unlock()
		if checked.RequiresTerminal {
			fail(errors.New("this connection requires a controlled web terminal; call open_terminal with this session_id"))
			return
		}
		if checked.Status != "awaiting_approval" {
			break
		}
		info.Status = checked.Status
		s.mu.Lock()
		s.info.Status = checked.Status
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			fail(ctx.Err())
			return
		case <-time.After(2 * time.Second):
		}
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		fail(err)
		return
	}
	defer clear(private)
	sshPublic, err := gossh.NewPublicKey(public)
	if err != nil {
		fail(err)
		return
	}
	if err = r.journal.Intent(info.ActionID); err != nil {
		fail(err)
		return
	}
	var token model.ConnectToken
	err = r.sessionCall(ctx, info, "credentials", map[string]any{"public_key": strings.TrimSpace(string(gossh.MarshalAuthorizedKey(sshPublic)))}, &token)
	if err != nil {
		fail(err)
		return
	}
	if token.Account.IsSSHCertificate() {
		token.Account.SSHCertificatePrivateKey = private
	}
	if err = r.journal.Append(info.ActionID, "running", map[string]any{"phase": "connecting"}); err != nil {
		fail(err)
		return
	}
	connection, err := assetexec.Open(ctx, &token, assetexec.Options{JMS: r.jms, RemoteAddr: remoteAddr, LoginFrom: agentLoginFrom, ConnectTimeout: 30 * time.Second, MaxFileBytes: r.opts.MaxFileBytes, MaxOutputBytes: r.opts.MaxOutputBytes, MaxRows: 1000})
	if err != nil {
		fail(err)
		return
	}
	ids := connection.TerminalSessionIDs()
	terminal := token.CreateSession(remoteAddr, model.LabelField(agentLoginFrom), model.NORMALType)
	managedTerminal := len(ids) == 0
	if len(ids) == 0 {
		terminal.ID = uuid.NewString()
		created, createErr := r.jms.CreateSession(terminal)
		if createErr != nil {
			_ = connection.Close()
			fail(errors.New("could not register the audited terminal session"))
			return
		}
		ids = []string{created.ID}
		terminal.ID = created.ID
		_, _ = r.jms.SessionSuccess(created.ID)
	}
	for _, id := range ids {
		if err = r.sessionCall(ctx, info, "bind", map[string]any{"terminal_session_id": id}, &map[string]any{}); err != nil {
			_ = connection.Close()
			if managedTerminal {
				_, _ = session.Finish(r.jms, id, 0)
			}
			fail(err)
			return
		}
		info.TerminalSessionID = id
	}
	info.Capabilities = executionCapabilities(info.Capabilities, connection)
	if err = r.journal.SaveSession(info); err != nil {
		_ = connection.Close()
		if managedTerminal {
			_, _ = session.Finish(r.jms, info.TerminalSessionID, 0)
		}
		fail(err)
		return
	}
	if err = r.journal.Append(info.ActionID, "succeeded", map[string]any{"session_id": info.ID, "terminal_session_ids": ids, "capabilities": info.Capabilities}); err != nil {
		_ = connection.Close()
		fail(err)
		return
	}
	s.mu.Lock()
	s.connection = connection
	s.info.Capabilities = info.Capabilities
	s.info.TerminalSessionID = info.TerminalSessionID
	s.info.Status = "active"
	s.lastUsed = time.Now()
	s.mu.Unlock()
	for _, id := range ids {
		terminal.ID = id
		terminal.TokenId = token.Id
		r.registerSessionControl(s, terminal)
	}
}

func (r *Runtime) getSession(p Principal, id string, requireConnection bool) (*liveSession, error) {
	r.mu.Lock()
	s := r.sessions[id]
	r.mu.Unlock()
	if s == nil {
		return nil, errors.New("asset session is unavailable; establish a new session")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner != owner(p) {
		return nil, errors.New("session does not belong to this authorization")
	}
	if !s.info.ExpiresAt.IsZero() && !s.info.ExpiresAt.After(time.Now()) {
		s.closing = true
		return nil, errors.New("asset session expired; establish a new session")
	}
	if s.closing || (requireConnection && (s.connection == nil || s.info.Status != "active")) {
		return nil, errors.New("asset session is not ready")
	}
	s.lastUsed = time.Now()
	return s, nil
}

func (r *Runtime) Submit(ctx context.Context, p Principal, sessionID, kind, key string, request map[string]any) (Action, error) {
	if err := r.available(); err != nil {
		return Action{}, err
	}
	if !identifier.MatchString(key) {
		return Action{}, errors.New("a stable idempotency_key is required")
	}
	if kind == "file_write" {
		content, ok := request["content"].(string)
		if !ok || len(content) > 64<<10 {
			return Action{}, errors.New("use file_write(operation=upload) for content larger than 64 KiB")
		}
	}
	s, err := r.getSession(p, sessionID, kind != "open_terminal")
	if err != nil {
		return Action{}, err
	}
	if kind == "execute_command" {
		var command assetexec.Request
		if err = decodeRequest(request, &command); err != nil {
			return Action{}, err
		}
		if len(command.Command) == 0 || len(command.Command) > 4096 {
			return Action{}, errors.New("command must contain between 1 and 4096 bytes")
		}
		s.mu.Lock()
		if s.closing || s.connection == nil {
			s.mu.Unlock()
			return Action{}, errors.New("asset session is closing")
		}
		protocol := s.connection.Protocol()
		s.mu.Unlock()
		if protocol != "ssh" && (command.Cwd != "" || len(command.Env) != 0) {
			return Action{}, errors.New("cwd and env apply only to SSH")
		}
		if protocol == "k8s" {
			command.Command, err = assetexec.PrepareKubernetesCommand(command.Command)
			if err != nil {
				return Action{}, err
			}
			request["command"] = command.Command
		}
		prepared, prepareErr := assetexec.PrepareCommand(command)
		if prepareErr != nil {
			return Action{}, prepareErr
		}
		request["prepared_command"] = prepared
	}
	var action Action
	err = r.core.Call(ctx, "actions/", map[string]any{"context_token": p.ContextToken, "session_id": sessionID, "kind": kind, "idempotency_key": key, "request": request}, &action)
	if err != nil {
		return action, err
	}
	if !identifier.MatchString(action.ID) {
		return action, &CoreError{Status: http.StatusBadGateway, Operation: "actions/"}
	}
	action.ActionID = action.ID
	action.SessionID = sessionID
	if action.Kind == "" {
		action.Kind = kind
	}
	if action.Request == nil {
		action.Request = request
	}
	s.mu.Lock()
	info := s.info
	s.mu.Unlock()
	if err = r.journal.PutAction(action, info.SessionToken); err != nil {
		return Action{}, err
	}
	if terminalState(action.Status) {
		_, _ = r.journal.SyncCore(action)
		return action, nil
	}
	if local, readErr := r.journal.Action(action.ID); readErr == nil && (local.Dispatched || terminalState(local.Action.Status)) {
		if terminalState(local.Action.Status) || local.Action.Status == "awaiting_input" {
			action.Status, action.Result, action.AuditStatus = local.Action.Status, local.Action.Result, local.Action.AuditStatus
		}
		return action, nil
	}
	if kind == "file_upload" {
		// Upload content must be durably staged and verified before dispatch.
		authorized, err := r.authorize(ctx, action, info)
		if err == nil && authorized.Status == "queued" {
			if record, readErr := r.journal.Action(action.ID); readErr == nil && record.Artifact == "" && !record.Dispatched && !terminalState(record.Action.Status) {
				authorized.NextStep = "upload_bytes"
			}
		}
		return authorized, err
	}
	err = r.enqueue(action, s)
	if err != nil {
		r.finish(action.ID, "rejected", map[string]any{"error": err.Error()})
	}
	return action, err
}

func (r *Runtime) authorize(ctx context.Context, action Action, s Session) (Action, error) {
	path, err := operationPath("actions", action.ID, "authorize")
	if err != nil {
		return action, err
	}
	var result Action
	err = r.core.Call(ctx, path, map[string]any{"session_token": s.SessionToken}, &result)
	if result.ID == "" {
		result.ID = action.ID
	}
	result.ActionID = result.ID
	if result.SessionID == "" {
		result.SessionID = action.SessionID
	}
	if result.Kind == "" {
		result.Kind = action.Kind
	}
	if result.Request == nil {
		result.Request = action.Request
	}
	return result, err
}

func (r *Runtime) enqueue(action Action, s *liveSession) error {
	r.mu.Lock()
	if _, exists := r.jobs[action.ID]; exists {
		r.mu.Unlock()
		return nil
	}
	if r.closing || r.storageErr != nil {
		r.mu.Unlock()
		return errors.New("execution service is unavailable")
	}
	if len(r.jobs) >= r.opts.MaxPending {
		r.mu.Unlock()
		return capacityError("operation queue capacity reached")
	}
	ctx, cancel := context.WithCancel(r.ctx)
	r.jobs[action.ID] = cancel
	s.mu.Lock()
	if s.closing || (s.connection == nil && action.Kind != "open_terminal") {
		s.mu.Unlock()
		delete(r.jobs, action.ID)
		r.mu.Unlock()
		cancel()
		return errors.New("asset session is closing")
	}
	s.active++
	s.mu.Unlock()
	r.wg.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		defer cancel()
		defer func() {
			s.mu.Lock()
			s.active--
			s.lastUsed = time.Now()
			s.mu.Unlock()
			r.mu.Lock()
			delete(r.jobs, action.ID)
			r.mu.Unlock()
		}()
		r.run(ctx, action, s)
	}()
	return nil
}

func (r *Runtime) run(ctx context.Context, action Action, s *liveSession) {
	queueTimeout := r.opts.QueueTimeout
	if queueTimeout == 0 {
		queueTimeout = time.Duration(config.DefaultMCPQueueTimeout) * time.Second
	}
	queueCtx, stopWaiting := context.WithTimeout(ctx, queueTimeout)
	defer stopWaiting()
	s.mu.Lock()
	info := s.info
	s.mu.Unlock()
	finish := func(state string, result map[string]any) { r.finish(action.ID, state, result) }
	for {
		// Core reuses the ticket for this action ID even if the first response was lost.
		checked, err := checkApproval(queueCtx, action.Kind == "execute_command", func() (Action, error) {
			return r.authorize(queueCtx, action, info)
		})
		if err != nil {
			if queueCtx.Err() != nil {
				finish("expired", map[string]any{"error": "approval or queue timeout"})
			} else {
				finish("rejected", map[string]any{"error": err.Error()})
			}
			return
		}
		if terminalState(checked.Status) {
			_, _ = r.journal.SyncCore(checked)
			return
		}
		if checked.CancelRequested {
			finish("cancelled", map[string]any{"stop_confirmed": true})
			return
		}
		if checked.Status == "dispatching" || checked.Status == "running" || checked.Status == "awaiting_input" {
			return
		}
		if checked.Status == "queued" || checked.Status == "ready" {
			break
		}
		select {
		case <-queueCtx.Done():
			finish("expired", map[string]any{"error": "approval or queue timeout"})
			return
		case <-time.After(2 * time.Second):
		}
	}
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-queueCtx.Done():
		finish("expired", map[string]any{"error": "session queue timeout"})
		return
	}
	// Waiting behind work on the same connection must not consume another
	// session's global execution capacity.
	select {
	case r.running <- struct{}{}:
		defer func() { <-r.running }()
	case <-queueCtx.Done():
		finish("expired", map[string]any{"error": "queue timeout"})
		return
	}
	if queueCtx.Err() != nil {
		finish("expired", map[string]any{"error": "queue timeout"})
		return
	}
	stopWaiting()
	s.mu.Lock()
	unavailable := action.Kind != "open_terminal" && (s.connection == nil || s.info.Status != "active")
	s.mu.Unlock()
	if unavailable {
		finish("rejected", map[string]any{"error": "asset connection context is unavailable"})
		return
	}
	if err := r.available(); err != nil {
		finish("rejected", map[string]any{"error": err.Error()})
		return
	}
	if action.Kind != "open_terminal" {
		if err := r.sessionCall(ctx, info, "check", nil, &map[string]any{}); err != nil {
			finish("rejected", map[string]any{"error": err.Error()})
			return
		}
	}
	if err := r.journal.Intent(action.ID); err != nil {
		return
	}
	path, _ := operationPath("actions", action.ID, "claim")
	var claim struct {
		Action
		Claimed bool `json:"claimed"`
	}
	if err := r.core.Call(ctx, path, map[string]any{"session_token": info.SessionToken}, &claim); err != nil {
		finish("unknown", map[string]any{"error": "dispatch claim could not be confirmed"})
		return
	}
	if !claim.Claimed {
		if terminalState(claim.Status) {
			_, _ = r.journal.SyncCore(claim.Action)
		} else if claim.Status == "awaiting_approval" || claim.Status == "queued" {
			finish("rejected", map[string]any{"error": "authorization changed before dispatch; submit a new operation after review"})
		}
		return
	}
	if action.Kind == "open_terminal" {
		finish("awaiting_input", map[string]any{"handoff_url": claim.HandoffURL, "requires_user": true})
		return
	}
	if err := r.journal.Append(action.ID, "running", map[string]any{"phase": "dispatch"}); err != nil {
		finish("failed", map[string]any{"error": "execution did not start because audit persistence failed"})
		return
	}
	timeout := 120 * time.Second
	var timing struct {
		Seconds int `json:"timeout_seconds"`
	}
	if decodeRequest(action.Request, &timing) == nil && timing.Seconds > 0 {
		timeout = time.Duration(timing.Seconds) * time.Second
	}
	if timeout > 10*time.Minute {
		timeout = 10 * time.Minute
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	guardDone := make(chan struct{})
	go r.guard(execCtx, cancel, info, action.ID, guardDone)
	defer func() { cancel(); <-guardDone }()
	result, state := r.execute(execCtx, action, s)
	finish(state, result)
}

func (r *Runtime) guard(ctx context.Context, cancel context.CancelFunc, s Session, id string, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var check struct {
				CancelRequested []string `json:"cancel_requested_actions"`
			}
			if err := r.sessionCall(ctx, s, "check", nil, &check); err != nil || slices.Contains(check.CancelRequested, id) {
				cancel()
				return
			}
		}
	}
}

func (r *Runtime) execute(ctx context.Context, action Action, s *liveSession) (map[string]any, string) {
	if action.Kind != "execute_command" {
		result, state := r.executeFile(ctx, action, s)
		if ctx.Err() != nil {
			s.mu.Lock()
			s.info.Status = "context_lost"
			s.closing = true
			s.mu.Unlock()
			result["context_lost"] = true
		}
		return result, state
	}
	var command assetexec.Request
	if err := decodeRequest(action.Request, &command); err != nil {
		return map[string]any{"error": err.Error()}, "failed"
	}
	var outputMu sync.Mutex
	var written int64
	emit := func(stream string, data []byte) error {
		outputMu.Lock()
		defer outputMu.Unlock()
		if written+int64(len(data)) > r.opts.MaxOutputBytes {
			return errors.New("execution evidence output limit exceeded")
		}
		for len(data) > 0 {
			n := min(len(data), 16<<10)
			if err := r.journal.Append(action.ID, "running", map[string]any{"stream": stream, "data": base64.StdEncoding.EncodeToString(data[:n]), "encoding": "base64"}); err != nil {
				return err
			}
			written += int64(n)
			data = data[n:]
		}
		return nil
	}
	s.mu.Lock()
	connection := s.connection
	s.mu.Unlock()
	result, err := connection.Execute(ctx, command, emit)
	if result.ContextLost {
		s.mu.Lock()
		s.info.Status = "context_lost"
		s.closing = true
		s.mu.Unlock()
	}
	payload := map[string]any{"exit_code": result.ExitCode, "rows_affected": result.RowsAffected, "output_truncated": result.Truncated || errors.Is(err, ErrEvidenceLimit), "stop_confirmed": result.StopConfirmed, "context_lost": result.ContextLost}
	if result.PipelineState != "" {
		payload["pipeline_state"], payload["had_errors"] = result.PipelineState, result.HadErrors
	}
	if err != nil {
		payload["error"] = err.Error()
		if result.Dispatched && !result.Completed {
			return payload, "unknown"
		}
		return payload, "failed"
	}
	if result.ExitCode != nil && *result.ExitCode != 0 {
		return payload, "failed"
	}
	return payload, "succeeded"
}

func (r *Runtime) Get(ctx context.Context, p Principal, id string, offset, limit int64) (Action, error) {
	return r.GetPage(ctx, p, id, offset, limit, "")
}

func (r *Runtime) GetPage(ctx context.Context, p Principal, id string, offset, limit int64, value string) (Action, error) {
	cursor := outputCursor{Offset: offset}
	if value != "" {
		var err error
		cursor, err = readOutputCursor(value, id)
		if err != nil || (offset != 0 && offset != cursor.Offset) {
			return Action{}, errors.New("invalid output cursor or conflicting offset")
		}
		offset = cursor.Offset
	}
	action, err := r.getAction(ctx, p, id, offset, limit)
	if err != nil {
		return action, err
	}
	renderOutput(&action, cursor, value != "" || offset == 0)
	describeAction(&action, p)
	if action.Transfer != nil {
		if rec, readErr := r.journal.Action(id); readErr == nil && rec.Artifact != "" && rec.Action.AuditStatus == "delivered" && !rec.ExpiresAt.IsZero() {
			if action.Transfer.ExpiresAt == nil || rec.ExpiresAt.Before(*action.Transfer.ExpiresAt) {
				action.Transfer.ExpiresAt = &rec.ExpiresAt
			}
		}
	}
	return action, nil
}

func (r *Runtime) getAction(ctx context.Context, p Principal, id string, offset, limit int64) (Action, error) {
	path, err := operationPath("actions", id, "get")
	if err != nil {
		return Action{}, err
	}
	if offset < 0 || offset > 1000000 || limit < 1 || limit > 32 {
		return Action{}, errors.New("invalid event page bounds")
	}
	var action Action
	for attempt := 0; attempt < 2; attempt++ {
		// A fresh decode prevents a null/missing page field from retaining data
		// from the previous response. Every lookup rechecks Core ownership.
		action = Action{}
		if err = r.core.Call(ctx, path, map[string]any{"context_token": p.ContextToken, "offset": offset, "limit": limit}, &action); err != nil {
			return Action{}, err
		}
		if action.ID != id {
			return Action{}, errors.New("authorization service returned a different action")
		}
		action.ActionID = id
		action.NextOffset = nil
		action.EvidencePending = false
		if terminalState(action.Status) {
			_, _ = r.journal.SyncCore(action)
		}
		connectionPending := false
		local, readErr := r.journal.Action(id)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return Action{}, readErr
		}
		if readErr == nil {
			// Core omits submitted requests; upload descriptors still need the
			// approved size and digest from this node's durable request.
			if action.Kind == "file_upload" && action.Request == nil {
				action.Request = local.Action.Request
			}
			if action.Kind == "file_upload" && action.Status == "queued" && local.Artifact == "" && !local.Dispatched && !terminalState(local.Action.Status) {
				action.NextStep = "upload_bytes"
			}
			if !terminalState(action.Status) && (terminalState(local.Action.Status) || local.Action.Status == "awaiting_input") {
				// Core must observe the connection's success before it accepts
				// commands. Reporting local success here would race that gate.
				connectionPending = action.Kind == "connect_asset" || local.Action.Kind == "connect_asset"
				if !connectionPending {
					action.Status = local.Action.Status
				}
				action.Result = local.Action.Result
			}
			action.AuditStatus = local.Action.AuditStatus
			action.LastSequence = max(action.LastSequence, local.Sequence)
			pending, err := r.journal.ActionEvents(id, uint64(offset), int(limit))
			if err != nil {
				return Action{}, err
			}
			action.Events = append(action.Events, pending...)
		}
		slices.SortStableFunc(action.Events, func(a, b Event) int {
			if a.Sequence < b.Sequence {
				return -1
			}
			if a.Sequence > b.Sequence {
				return 1
			}
			return 0
		})
		if len(action.Events) > 0 {
			action.LastSequence = max(action.LastSequence, action.Events[len(action.Events)-1].Sequence)
		}
		continuous := make([]Event, 0, min(int(limit), len(action.Events)))
		last := uint64(offset)
		for _, event := range action.Events {
			if event.Sequence <= last {
				continue
			}
			if event.Sequence != last+1 || len(continuous) == int(limit) {
				break
			}
			event.SessionToken = ""
			continuous = append(continuous, event)
			last = event.Sequence
		}
		action.Events = continuous
		gap := len(continuous) < int(limit) && last < action.LastSequence
		if (gap || connectionPending) && attempt == 0 {
			// Flush may have acknowledged an event after Core's snapshot but
			// before the outbox read. One fresh lookup can recover that gap.
			continue
		}
		action.EvidencePending = gap || connectionPending
		if last < action.LastSequence || action.EvidencePending {
			next := int64(last)
			action.NextOffset = &next
		}
		break
	}
	return action, nil
}

func (r *Runtime) Cancel(ctx context.Context, p Principal, id string) (Action, error) {
	path, err := operationPath("actions", id, "cancel")
	if err != nil {
		return Action{}, err
	}
	var action Action
	if err = r.core.Call(ctx, path, map[string]any{"context_token": p.ContextToken}, &action); err != nil {
		return action, err
	}
	action.ActionID = action.ID
	if terminalState(action.Status) {
		_, _ = r.journal.SyncCore(action)
	}
	r.mu.Lock()
	cancel := r.jobs[id]
	if cancel == nil {
		for _, s := range r.sessions {
			s.mu.Lock()
			if s.info.ActionID == id {
				cancel = s.connectCancel
			}
			s.mu.Unlock()
			if cancel != nil {
				break
			}
		}
	}
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return action, nil
}

func (r *Runtime) Disconnect(ctx context.Context, p Principal, id string) (map[string]any, error) {
	// The Core session lookup checks current user/org/client ownership even
	// when the process-local connection is already gone.
	r.mu.Lock()
	s := r.sessions[id]
	r.mu.Unlock()
	if s == nil {
		return nil, errors.New("asset session is unavailable or already closed")
	}
	s.mu.Lock()
	if s.owner != owner(p) {
		s.mu.Unlock()
		return nil, errors.New("session does not belong to this authorization")
	}
	info := s.info
	s.mu.Unlock()
	if _, err := r.RecoverSession(ctx, p, info.ID, ""); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.closing = true
	active := s.active
	s.mu.Unlock()
	status := "draining"
	if active == 0 {
		r.closeSession(s)
		status = "closed"
	}
	return map[string]any{"session_id": id, "status": status, "active_operations": active, "audit_status": "pending"}, nil
}

func (r *Runtime) closeSession(s *liveSession) {
	s.mu.Lock()
	if s.active > 0 || s.closingNow {
		s.mu.Unlock()
		return
	}
	s.closing = true
	s.closingNow = true
	connection := s.connection
	s.connection = nil
	info := s.info
	s.mu.Unlock()
	if connection != nil {
		_ = connection.Close()
	}
	if info.TerminalSessionID != "" {
		session.RemoveSessionById(info.TerminalSessionID)
	}
	// Persisted session capabilities let maintenance retry Core closure after
	// an outage or process restart; releasing a transport never waits on it.
	r.removeSession(info.ID)
}

func (r *Runtime) flush(parent context.Context) {
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	events, err := r.journal.Pending(128)
	if err != nil {
		logger.Errorf("Read Agent audit outbox: %v", err)
		return
	}
	failed := map[string]bool{}
	for _, event := range events {
		if ctx.Err() != nil {
			return
		}
		if failed[event.ActionID] {
			continue
		}
		path, err := operationPath("actions", event.ActionID, "events")
		if err != nil {
			return
		}
		err = r.core.Call(ctx, path, event, &map[string]any{})
		if err != nil {
			failed[event.ActionID] = true
			if time.Since(r.lastAuditFailure) >= time.Minute {
				logger.Errorf("Agent audit delivery remains pending for action %s: %v", event.ActionID, err)
				r.lastAuditFailure = time.Now()
			}
			continue
		}
		if err = r.journal.Ack(event); err != nil {
			return
		}
	}
}

func (r *Runtime) reconcileSessions(ctx context.Context) {
	for range 128 {
		if ctx.Err() != nil {
			return
		}
		info, err := r.journal.NextSession()
		if err != nil || info == nil {
			return
		}
		r.mu.Lock()
		active := r.sessions[info.ID] != nil
		r.mu.Unlock()
		if active {
			continue
		}
		// Agent actions have their own audit log and create no terminal command records.
		if err = r.sessionCall(ctx, *info, "close", map[string]any{"command_amount": 0}, &map[string]any{}); err == nil {
			_ = r.journal.DeleteSession(info.ID)
		}
	}
}

func (r *Runtime) reconcile(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	// Reserve time for actions even when closing an orphaned session is slow.
	sessionCtx, stop := context.WithTimeout(ctx, 2*time.Second)
	r.reconcileSessions(sessionCtx)
	stop()
	more := true
	for page := 0; page < 128 && more; page++ {
		if ctx.Err() != nil {
			return
		}
		waiting, hasMore, err := r.journal.Unfinished(1)
		if err != nil {
			return
		}
		more = hasMore
		if len(waiting) == 0 {
			continue
		}
		rec := waiting[0]
		// Authorization returns existing final states without re-executing or
		// requesting credentials. Active workers own their own state updates.
		r.mu.Lock()
		_, working := r.jobs[rec.Action.ID]
		s := r.sessions[rec.Action.SessionID]
		r.mu.Unlock()
		if working || (s != nil && rec.Action.Kind == "connect_asset") {
			continue
		}
		if action, err := r.authorize(ctx, rec.Action, Session{ID: rec.Action.SessionID, SessionToken: rec.SessionToken}); err == nil {
			_, _ = r.journal.SyncCore(action)
		}
	}
}

func (r *Runtime) expireIdleSessions() {
	r.mu.Lock()
	count := min(len(r.sessions), 128)
	r.mu.Unlock()
	now := time.Now()
	for range count {
		s := r.nextSession(&r.idleNext)
		if s == nil {
			return
		}
		s.mu.Lock()
		expired := !s.info.ExpiresAt.IsZero() && !s.info.ExpiresAt.After(now)
		closeIt := s.active == 0 && (s.closing || expired || now.Sub(s.lastUsed) > r.opts.IdleTimeout)
		s.mu.Unlock()
		if closeIt {
			r.closeSession(s)
		}
	}
}

func (r *Runtime) maintain() {
	defer r.wg.Done()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	lastCleanup := time.Time{}
	lastAuthorityCheck := time.Time{}
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-tick.C:
			r.flush(r.ctx)
			if time.Since(lastAuthorityCheck) >= 5*time.Second {
				r.checkSessionAuthorities(r.ctx)
				lastAuthorityCheck = time.Now()
			}
			r.expireIdleSessions()
			if time.Since(lastCleanup) > 30*time.Second {
				r.reconcile(r.ctx)
				r.cleanupFiles()
				lastCleanup = time.Now()
			}
		}
	}
}

func (r *Runtime) Close() error {
	r.mu.Lock()
	r.closing = true
	r.mu.Unlock()
	r.cancel()
	r.wg.Wait()
	r.mu.Lock()
	sessions := make([]*liveSession, 0, len(r.sessions))
	for _, s := range r.sessions {
		sessions = append(sessions, s)
	}
	r.mu.Unlock()
	for _, s := range sessions {
		r.closeSession(s)
	}
	r.flush(context.Background())
	r.reconcile(context.Background())
	return r.journal.Close()
}

func (r *Runtime) cleanupFiles() {
	paths, err := r.journal.Prune(time.Now())
	if err != nil {
		logger.Errorf("Prune Agent audit journal: %v", err)
		return
	}
	for _, path := range paths {
		if filepath.Dir(path) == filepath.Join(r.opts.Directory, "files") {
			_ = os.Remove(path)
		}
	}
	// Interrupted staging files have no live owner after a restart. Retain
	// completed artifacts for 24 hours; never unlink an active operation.
	entries, err := os.ReadDir(filepath.Join(r.opts.Directory, "files"))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		ext := filepath.Ext(name)
		if ext != ".part" && ext != ".data" {
			continue
		}
		id := strings.TrimSuffix(name, ext)
		info, err := entry.Info()
		if err != nil || time.Since(info.ModTime()) < 24*time.Hour {
			continue
		}
		if _, err := r.journal.Action(id); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		_ = os.Remove(filepath.Join(r.opts.Directory, "files", name))
	}
}

func (r *Runtime) String() string {
	return "agent execution service"
}
