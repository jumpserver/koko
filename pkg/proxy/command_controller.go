package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jumpserver/koko/pkg/commandcontrol"
	"github.com/jumpserver/koko/pkg/exchange"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/pkg/utils"
	"github.com/jumpserver/koko/sdk-go/model"
)

// The bridge derives this identity from authenticated room input. The raw
// child protocol carries no display name, user ID, source, or grant.
type databaseActor struct {
	user     CurrentActiveUser
	terminal string
	source   int
	primary  bool
}

func actorForInput(meta exchange.MetaMessage) (databaseActor, bool) {
	if !meta.Writable || meta.UserId == "" || meta.User == "" || meta.TerminalId == "" ||
		(meta.Source != model.CommandSourceManual && meta.Source != model.CommandSourceAI) {
		return databaseActor{}, false
	}
	return databaseActor{user: CurrentActiveUser{UserId: meta.UserId, User: meta.User, RemoteAddr: meta.RemoteAddr},
		terminal: meta.TerminalId, source: meta.Source, primary: meta.Primary}, true
}

type databaseCommand struct {
	ExecutedCommand
	actor    databaseActor
	kind     commandcontrol.CommandKind
	private  bool
	parentID uint64
}

type databaseController struct {
	server             *Server
	notices            chan databaseNotice
	mongoOperationACLs model.CommandACLs
	// Serve serializes callbacks. A MongoDB script or Redis cluster command
	// can have one operation pending beneath its own execution record.
	pending     map[uint64]*databaseCommand
	queued      map[uint64]*databaseCommand
	queuedBytes int

	active           atomic.Bool
	inputMu          sync.Mutex
	issued, consumed uint64
	fresh            bool
	owner            databaseActor
	prompt           *databaseConfirmation
}

const databaseApprovalTimeout = 15 * time.Minute

func newDatabaseController(s *Server) *databaseController {
	c := &databaseController{server: s, notices: make(chan databaseNotice), pending: make(map[uint64]*databaseCommand), queued: make(map[uint64]*databaseCommand)}
	if s.isDatabaseSession() && s.connOpts.authInfo.Protocol == srvconn.ProtocolMongoDB {
		// Review the submitted JavaScript only. Filter before matching so a
		// review rule cannot shadow a later denial on the evaluated operation.
		for _, rule := range s.commandACLs {
			if rule.Action != model.ActionReview {
				c.mongoOperationACLs = append(c.mongoOperationACLs, rule)
			}
		}
	}
	return c
}

// Existing ACLs can match text as originally typed, including one line of a
// multiline paste. Preserve first-match ordering for each representation.
// A single Core command record and review can carry only one restrictive ACL.
func matchDatabaseACL(rules model.CommandACLs, representations ...string) (CommandACLDecision, error) {
	best := CommandACLDecision{Action: model.ActionUnknown}
	if len(representations) == 0 {
		return best, errors.New("missing database operation name")
	}
	if len(rules) == 0 {
		return best, nil
	}
	var conflict error
	for _, text := range representations {
		if text == "" {
			continue
		}
		inputs := []string{text}
		// The terminal parser trims command boundaries. A pasted block can
		// contain CR or CRLF while usql joins readline input with LF.
		block := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"))
		if block != text {
			inputs = append(inputs, block)
		}
		if strings.Contains(block, "\n") {
			inputs = append(inputs, strings.ReplaceAll(block, "\n", "\r"), strings.ReplaceAll(block, "\n", "\r\n"))
			for line := range strings.SplitSeq(block, "\n") {
				if line = strings.TrimSpace(line); line != "" {
					inputs = append(inputs, line)
				}
			}
		}
		for _, input := range inputs {
			match := matchCommandACL(rules, input, false)
			switch match.Action {
			case model.ActionUnknown:
			case model.ActionAccept:
				if best.Action == model.ActionUnknown {
					best = match
				}
			case model.ActionReject:
				return match, nil
			default:
				if best.Action == model.ActionAccept || best.Action == model.ActionUnknown {
					best = match
				} else if match.Action != best.Action || match.ACLID != best.ACLID || match.ItemID != best.ItemID {
					conflict = errors.New("command matches multiple restrictive ACL rules and must be run separately")
				}
			}
		}
	}
	return best, conflict
}

func (c *databaseController) Authorize(ctx context.Context, req commandcontrol.Request) (decision commandcontrol.Decision, err error) {
	deny := func(message string) (commandcontrol.Decision, error) {
		return commandcontrol.Decision{ID: req.ID, Action: commandcontrol.Deny, Message: message}, nil
	}
	abort := func(message string) (commandcontrol.Decision, error) {
		return commandcontrol.Decision{ID: req.ID, Action: commandcontrol.Abort, Message: message}, nil
	}
	if len(c.pending) >= 2 || c.pending[req.ID] != nil || c.queued[req.ID] != nil {
		return commandcontrol.Decision{}, errors.New("unexpected database command")
	}
	c.inputMu.Lock()
	actor := c.owner
	c.inputMu.Unlock()
	s := c.server
	input := req.Command
	aclInputs := []string{req.Command, req.Raw}
	nested := req.Kind == commandcontrol.KindMongoOperation || req.Kind == commandcontrol.KindRedisOperation
	if nested {
		// Reconstruct the secondary ACL representation from the actual command.
		// A child-provided label cannot override an anchored command-name rule.
		input, aclInputs = nestedOperationInputs(req)
	}
	auditInput, reviewable := s.databaseDisplayInput(input)
	item := &databaseCommand{
		ExecutedCommand: ExecutedCommand{Command: auditInput, CreatedDate: time.Now(), Source: actor.source, User: actor.user},
		actor:           actor, kind: req.Kind, private: !reviewable, parentID: req.ParentID,
	}
	c.pending[req.ID] = item
	parent := c.pending[req.ParentID]
	if nested {
		if req.ParentID == 0 || parent == nil || parent == item ||
			(req.Kind == commandcontrol.KindMongoOperation && parent.kind != commandcontrol.KindMongoDB) ||
			(req.Kind == commandcontrol.KindRedisOperation && parent.kind != commandcontrol.KindRedis) {
			return abort("database operation has no active command")
		}
		item.actor, item.User, item.Source = parent.actor, parent.User, parent.Source
	} else if req.ParentID != 0 || len(c.pending) != 1 {
		return abort("unexpected nested database command")
	}
	c.active.Store(true)
	if item.actor.terminal == "" {
		return abort("database command has no authenticated input owner")
	}
	if req.Blocked {
		item.Command = commandcontrol.LocalRejection(req.Kind).Command
		item.RiskLevel = model.RejectLevel
		return deny("database operation rejected locally")
	}
	if req.Kind == commandcontrol.KindRedis && len(c.queued) != 0 {
		name, _, _ := strings.Cut(req.Command, "\n")
		if name != "EXEC" && name != "DISCARD" && len(item.Command)+c.queuedBytes > commandcontrol.MaxCommandBytes {
			item.RiskLevel = model.RejectLevel
			return deny("Redis transaction exceeds the command audit limit")
		}
	}
	if req.Oversized {
		item.Command = "[command exceeds authorization size limit]"
		item.RiskLevel = model.RejectLevel
		return deny("database command exceeds authorization size limit")
	}
	if err := ctx.Err(); err != nil {
		return commandcontrol.Decision{}, err
	}
	if err := s.CheckAgentToolExecution(); err != nil {
		return deny(err.Error())
	}
	if !s.allowsCommandKind(req.Kind) {
		return deny("unsupported command kind for database session")
	}
	forbidden := func(text string) (commandcontrol.Decision, error) {
		lang := s.connOpts.getLang()
		command := terminalReviewText(text)
		// Bound only the terminal notice, leaving the ACL input and audit intact.
		limit := commandcontrol.MaxMessageBytes - len(utils.WrapperString(commandForbiddenMessage(lang, "..."), utils.Red))
		if len(command) > limit {
			command = strings.ToValidUTF8(command[:limit], "") + "..."
		}
		message := utils.WrapperString(commandForbiddenMessage(lang, command), utils.Red)
		return commandcontrol.Decision{ID: req.ID, Action: commandcontrol.Deny, Message: message, Notice: true}, nil
	}
	rules := s.commandACLs
	if req.Kind == commandcontrol.KindMongoOperation {
		rules = c.mongoOperationACLs
	}
	rule, err := matchDatabaseACL(rules, aclInputs...)
	item.CmdFilterACLId, item.CmdGroupId = rule.ACLID, rule.ItemID
	if err != nil {
		item.RiskLevel = model.RejectLevel
		return forbidden(item.Command)
	}
	if item.actor.primary && item.actor.source == model.CommandSourceAI && req.ParentID == 0 && s.consumeDatabaseGrant(req, rule) {
		if rule.Action == model.ActionReview {
			item.RiskLevel = model.ReviewAccept
		} else {
			item.RiskLevel = model.WarningLevel
		}
		rule.Action = model.ActionAccept
	}
	switch rule.Action {
	case model.ActionReject:
		item.RiskLevel = model.RejectLevel
		// Match the terminal parser only when the match is part of the safe display text.
		if !nested && !item.private && rule.Matched != "" && strings.Contains(item.Command, rule.Matched) {
			return forbidden(rule.Matched)
		}
		return forbidden(item.Command)
	case model.ActionWarning:
		item.RiskLevel = model.WarningLevel
	case model.ActionNotifyAndWarn, model.ActionReview:
		item.RiskLevel = model.WarningLevel
		if rule.Action == model.ActionReview {
			item.RiskLevel = model.ReviewCancel
		}
		reviewText := item.Command
		if item.private {
			return forbidden(item.Command)
		}
		if nested {
			// Generated arguments can contain earlier query results. Only present
			// them if the actor already supplied this exact public command.
			if parent.private || req.Command != parent.Command {
				item.RiskLevel = model.RejectLevel
				return forbidden(item.Command)
			}
			reviewText = parent.Command
		}
		cancelRisk := item.RiskLevel
		deadline := time.Now().Add(databaseApprovalTimeout)
		approvalCtx, stop := context.WithDeadline(ctx, deadline)
		defer stop()
		defer func() {
			// Check the deadline even if a concurrent approval beat the timer callback.
			timedOut := !time.Now().Before(deadline) && approvalCtx.Err() != context.Canceled && ctx.Err() == nil
			if timedOut {
				message := s.connOpts.getLang().T("Command approval timed out. The command was not executed.")
				_ = c.display(ctx, utils.WrapperString(message, utils.Red)+utils.CharNewLine, nil)
			}
			c.inputMu.Lock()
			defer c.inputMu.Unlock()
			if ctx.Err() == nil && (timedOut || c.prompt != nil && c.prompt.interrupted) {
				item.RiskLevel = cancelRisk
				decision = commandcontrol.Decision{ID: req.ID, Action: commandcontrol.Cancel}
			}
			if decision.Action == commandcontrol.Cancel || decision.Action == commandcontrol.Deny {
				decision.InputOffset = c.issued
			}
			c.prompt = nil
		}()
		if err := c.confirm(approvalCtx, stop, item.actor, reviewText, rule.Action); err != nil {
			return abort(err.Error())
		}
		if err := s.CheckAgentToolExecution(); err != nil {
			return abort(err.Error())
		}
		if rule.Action == model.ActionReview {
			// Only send each ticket link once even when Core returns an open ticket repeatedly.
			var shown bool
			rule, err = s.reviewDisplayCommand(approvalCtx, rule, reviewText, func(update CommandACLDecision) {
				if !shown {
					shown = true
					message := commandReviewWaiting(s.connOpts.getLang(), terminalReviewText(reviewText),
						terminalReviewText(strings.Join(update.Reviewers, ", ")), terminalReviewText(update.DetailURL))
					if err := c.display(approvalCtx, message, nil); err != nil {
						stop()
					}
				}
			}, item.actor.user.UserId)
			if err != nil || rule.ReviewClosed {
				if cause := approvalCtx.Err(); cause != nil {
					return abort(cause.Error())
				}
				if cause := s.CheckAgentToolExecution(); cause != nil {
					return abort(cause.Error())
				}
				message := s.connOpts.getLang().T("The command review was closed. The command was not executed.")
				if err != nil {
					message = terminalReviewText(err.Error())
				}
				if err := c.display(approvalCtx, utils.WrapperString(message, utils.Red)+utils.CharNewLine, nil); err != nil {
					return abort(err.Error())
				}
				return commandcontrol.Decision{ID: req.ID, Action: commandcontrol.Cancel}, nil
			}
			approved := rule.Action == model.ActionAccept
			result := commandReviewResult(s.connOpts.getLang(), terminalReviewText(rule.Processor), approved)
			if err := c.display(approvalCtx, result+utils.CharNewLine, nil); err != nil {
				return abort(err.Error())
			}
			if !approved {
				item.RiskLevel = model.ReviewReject
				return forbidden(item.Command)
			}
			item.RiskLevel = model.ReviewAccept
		}
		if err := approvalCtx.Err(); err != nil {
			return abort(err.Error())
		}
		if err := s.CheckAgentToolExecution(); err != nil {
			return abort(err.Error())
		}
	case model.ActionAccept, model.ActionUnknown:
	default:
		return forbidden(item.Command)
	}
	if err := ctx.Err(); err != nil {
		return commandcontrol.Decision{}, err
	}
	if err := s.CheckAgentToolExecution(); err != nil {
		return deny(err.Error())
	}
	return commandcontrol.Decision{ID: req.ID, Action: commandcontrol.Allow}, nil
}

func (s *Server) allowsCommandKind(kind commandcontrol.CommandKind) bool {
	protocol := s.connOpts.authInfo.Protocol
	if !isDatabaseProtocol(protocol) {
		return false
	}
	if kind == commandcontrol.KindMeta {
		return true
	}
	switch protocol {
	case srvconn.ProtocolMongoDB:
		return kind == commandcontrol.KindMongoDB || kind == commandcontrol.KindMongoOperation
	case srvconn.ProtocolRedis:
		return kind == commandcontrol.KindRedis || kind == commandcontrol.KindRedisOperation
	default:
		return kind == commandcontrol.KindSQL
	}
}

// An MCP grant is bound to the submitted PTY command. A driver expansion,
// second statement on that line or nested operation needs its own decision.
func (s *Server) consumeDatabaseGrant(req commandcontrol.Request, rule CommandACLDecision) bool {
	switch rule.Action {
	case model.ActionWarning, model.ActionReview:
	default:
		return false
	}
	text := req.Command
	if req.Raw != "" {
		if strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(req.Raw), ";")) != strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(req.Command), ";")) {
			return false
		}
		text = req.Raw
	}
	grant, ok := s.consumeAgentToolCommandGrant(text)
	if !ok || grant.ACLID != rule.ACLID || grant.ItemID != rule.ItemID {
		return false
	}
	if rule.Action == model.ActionReview {
		return grant.Reviewed && grant.Action == model.ActionAccept
	}
	return grant.Action == rule.Action
}

func (c *databaseController) Report(_ context.Context, result commandcontrol.Result) error {
	record := c.pending[result.ID]
	if record == nil {
		record = c.queued[result.ID]
		if record == nil || result.Status == commandcontrol.Queued {
			return errors.New("unexpected database command result")
		}
		// The settlement has its own audit timestamp and the original request ID.
		record.CreatedDate = time.Now()
		delete(c.queued, result.ID)
		c.queuedBytes -= len(record.Command)
	} else {
		delete(c.pending, result.ID)
		if result.Status == commandcontrol.Queued {
			c.queued[result.ID] = record
			c.queuedBytes += len(record.Command)
		}
	}
	if len(c.pending) == 0 {
		c.active.Store(false)
	}
	item := &record.ExecutedCommand
	output := fmt.Sprintf("[%s]", result.Status)
	if result.Duration > 0 {
		output += " " + result.Duration.Round(time.Millisecond).String()
	}
	if result.RowsAffected != nil {
		output += fmt.Sprintf(" rows affected: %d", *result.RowsAffected)
	}
	if result.RowsReturned != nil {
		output += fmt.Sprintf(" rows returned: %d", *result.RowsReturned)
	}
	output += fmt.Sprintf(" request_id=%d source=%s", result.ID, databaseCommandSource(item.Source))
	if item.User.UserId != "" {
		output += " actor_id=" + item.User.UserId
	}
	if record.parentID != 0 {
		output += fmt.Sprintf(" parent_id=%d", record.parentID)
	}
	if result.SettledBy != 0 {
		output += fmt.Sprintf(" settled_by=%d", result.SettledBy)
	}
	output += databaseACLMetadata(item.CmdFilterACLId, item.CmdGroupId)
	if result.Summary != "" && !record.private && !c.server.containsSessionCredential(result.Summary) {
		output += " " + result.Summary
	}
	c.server.recordBackgroundCommand(c.server.GenerateCommandItem(item.User.User, item.Command, output, item))
	return nil
}

// Core's default command store retains the output and omits the structured rule IDs.
func databaseACLMetadata(aclID, groupID string) string {
	var metadata string
	if aclID != "" {
		metadata += " acl_id=" + aclID
	}
	if groupID != "" {
		metadata += " group_id=" + groupID
	}
	return metadata
}

func terminalReviewText(text string) string {
	quoted := strconv.QuoteToGraphic(text)
	return quoted[1 : len(quoted)-1]
}

type databaseNotice struct {
	text   string
	prompt *databaseConfirmation
}

func (c *databaseController) display(ctx context.Context, text string, prompt *databaseConfirmation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case c.notices <- databaseNotice{text: text, prompt: prompt}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *databaseController) render(notice databaseNotice) []byte {
	if notice.prompt != nil {
		c.inputMu.Lock()
		defer c.inputMu.Unlock()
		if notice.prompt != c.prompt || notice.prompt.interrupted || notice.prompt.answer == nil {
			return nil
		}
		notice.prompt.visible = true
	}
	return []byte(notice.text)
}

type databaseConfirmation struct {
	actor       databaseActor
	answer      chan struct{}
	visible     bool
	cancel      context.CancelFunc
	interrupted bool
}

func (c *databaseController) confirm(ctx context.Context, cancel context.CancelFunc, actor databaseActor, sql string, action model.CommandAction) error {
	answer := make(chan struct{}, 1)
	prompt := &databaseConfirmation{actor: actor, cancel: cancel, answer: answer}
	c.inputMu.Lock()
	c.prompt = prompt
	through := c.issued
	c.inputMu.Unlock()
	if err := commandcontrol.HoldEditorInput(ctx, through); err != nil {
		return err
	}
	lang := c.server.connOpts.getLang()
	message := commandWarningPrompt(lang)
	if action == model.ActionReview {
		message = commandReviewPrompt(lang, terminalReviewText(sql))
	}
	for {
		if err := c.display(ctx, utils.CharNewLine+message+utils.CharNewLine, prompt); err != nil {
			return err
		}
		select {
		case _, retry := <-answer:
			if !retry {
				return ctx.Err()
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *databaseController) filterConfirmation(actor databaseActor, data []byte) (consumed, busy bool) {
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	return c.filterConfirmationLocked(actor, data, false)
}

func (c *databaseController) filterConfirmationLocked(actor databaseActor, data []byte, fragment bool) (consumed, busy bool) {
	p := c.prompt
	if p == nil {
		return false, false
	}
	if p.actor.terminal != actor.terminal || p.actor.user.UserId != actor.user.UserId || p.actor.primary != actor.primary {
		return false, true
	}
	if actor.source == model.CommandSourceAI {
		// The agent may cancel its own submission. It cannot supply a human confirmation.
		if p.actor.source != model.CommandSourceAI || !bytes.Equal(data, []byte{CtrlC}) {
			return false, true
		}
	}
	// A separate interrupt must still work after a full read on a byte stream.
	if fragment && len(data) > 1 {
		return true, false
	}
	if bytes.IndexByte(data, CtrlC) >= 0 || bytes.IndexByte(data, CtrlD) >= 0 {
		p.interrupted = true
		p.cancel()
		return true, false
	}
	if !p.visible || p.answer == nil || p.interrupted {
		return true, false
	}
	if !fragment && len(data) == 1 {
		switch data[0] {
		case 'n', 'N':
			p.interrupted = true
			p.cancel()
			return true, false
		case 'y', 'Y':
			if !c.server.operationPaused.Load() {
				close(p.answer)
				p.answer = nil
			}
			return true, false
		}
	}
	select {
	case p.answer <- struct{}{}:
	default:
	}
	return true, false
}

// Ready is a physical read boundary reported by usql. A writer releases the
// editor only at a fresh logical command, after every byte that Koko reserved
// for its pipe has been consumed. This includes queued packets and pastes.
func (c *databaseController) Ready(_ context.Context, fresh bool, offset uint64) error {
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	if offset < c.consumed || offset > c.issued || c.active.Load() {
		return errors.New("invalid database input boundary")
	}
	c.consumed, c.fresh = offset, fresh
	c.releaseEditor()
	return nil
}

func (c *databaseController) releaseEditor() {
	if c.fresh && !c.active.Load() && c.consumed == c.issued {
		c.owner = databaseActor{}
	}
}

var errEditorBusy = errors.New("another input source owns the current database command; resubmit at the next prompt")
var errConfirmationOwner = errors.New("only the operator who submitted the command can answer this prompt")

// reserveInput runs before the nonblocking bridge hands the write to its
// worker. A short write terminates the session, so a child can never claim
// bytes for a future writer. No IPC or pipe I/O occurs under this lock.
func (c *databaseController) reserveInput(actor databaseActor, data []byte, fragment bool) (write, interrupt bool, err error) {
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	if consumed, busy := c.filterConfirmationLocked(actor, data, fragment); consumed {
		return false, false, nil
	} else if busy {
		if !fragment && len(data) == 1 && strings.ContainsRune("YyNn", rune(data[0])) {
			return false, false, errConfirmationOwner
		}
		return false, false, errEditorBusy
	}
	if c.owner.terminal != "" && c.owner != actor {
		return false, false, errEditorBusy
	}
	if c.server.operationPaused.Load() {
		return false, false, errors.New("the terminal session is paused")
	}
	if c.active.Load() && bytes.Equal(data, []byte{CtrlC}) {
		return false, true, nil
	}
	if uint64(len(data)) > ^uint64(0)-c.issued {
		return false, false, errors.New("database input limit exceeded")
	}
	c.owner = actor
	c.issued += uint64(len(data))
	return true, false, nil
}

func (c *databaseController) editorOwnedBy(actor databaseActor) bool {
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	return c.owner.terminal == actor.terminal && c.owner.user.UserId == actor.user.UserId
}

func nestedOperationInputs(req commandcontrol.Request) (audit string, aclInputs []string) {
	if req.Kind == commandcontrol.KindRedisOperation {
		name, _, _ := strings.Cut(req.Command, " ")
		switch name {
		case "CLUSTER", "SCAN", "INFO", "DBSIZE", "KEYS":
			return "[Redis Cluster " + name + "]", []string{req.Command, "Redis Cluster " + name}
		}
		return "[Redis operation]", []string{req.Command, "Redis operation"}
	}
	// BSON command order matters: the first field names the operation.
	// Never decode result-derived arguments into a display string.
	var body struct {
		Command json.RawMessage `json:"command"`
	}
	if json.Unmarshal([]byte(req.Command), &body) == nil {
		fields := json.NewDecoder(bytes.NewReader(body.Command))
		if open, err := fields.Token(); err == nil && open == json.Delim('{') {
			key, _ := fields.Token()
			if name, ok := key.(string); ok && name != "" {
				if label := commandcontrol.MongoOperationLabel(name); label != "MongoDB command" {
					return "[MongoDB " + label + "]", []string{req.Command, name}
				}
				// Keep the generic ACL label for existing rules. Only matching sees the actual key.
				return "[MongoDB operation]", []string{req.Command, "MongoDB command", name}
			}
		}
	}
	return "[MongoDB operation]", nil
}
