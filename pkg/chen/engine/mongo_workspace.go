package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jumpserver/koko/internal/dbconn"
	"github.com/jumpserver/koko/pkg/chen/core"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/mongoservice"
)

var mongoRoutes = []string{"databases", "collections", "metadata", "find", "sample", "aggregate", "preview", "explain", "insert", "replace", "update", "delete"}

func mongoOperations(masked bool) []string {
	if masked {
		// Calculated projections, pipelines, planner/validator literals and updates
		// lack a field-to-source mapping suitable for a masking policy.
		return []string{"databases", "collections", "find", "sample"}
	}
	return slices.Clone(mongoRoutes)
}

type mongoAuthorization struct {
	RequestID       string `json:"request_id"`
	SubmitReview    bool   `json:"submit_review"`
	ConfirmWarnings bool   `json:"confirm_warnings"`
}

func mongoArguments(op string, pipeline bool) (method string, keys []string) {
	find := []string{"filter", "projection", "sort", "collation", "hint", "skip", "limit", "maxTimeMS", "offset", "pageSize"}
	aggregate := []string{"pipeline", "collation", "hint", "offset", "pageSize", "maxTimeMS", "allowDiskUse"}
	switch op {
	case "databases":
		return "listDatabases", []string{"maxTimeMS"}
	case "collections":
		return "listCollections", []string{"maxTimeMS"}
	case "metadata":
		return "metadata", []string{"maxTimeMS"}
	case "sample":
		return "sample", []string{"pageSize", "maxTimeMS"}
	case "find":
		return "find", find
	case "preview", "aggregate":
		return "aggregate", aggregate
	case "explain":
		if pipeline {
			return "explain.aggregate", aggregate
		}
		return "explain.find", find
	case "insert":
		return "insertOne", []string{"document", "maxTimeMS"}
	case "replace":
		return "replaceOne", []string{"id", "document", "maxTimeMS"}
	case "update":
		return "updateOne", []string{"id", "update", "maxTimeMS"}
	case "delete":
		return "deleteOne", []string{"id", "maxTimeMS"}
	default:
		return "", nil
	}
}

// Decode JSON strings to their actual values before matching command ACLs,
// retaining the order of BSON operands (notably compound sort and index keys).
func mongoPolicyValue(raw json.RawMessage) (string, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return "", err
	}
	data := compact.Bytes()
	var text strings.Builder
	for len(data) > 0 {
		i := bytes.IndexByte(data, '"')
		if i < 0 {
			text.Write(data)
			break
		}
		text.Write(data[:i])
		data = data[i:]
		j := 1
		for j < len(data) && data[j] != '"' {
			if data[j] == '\\' {
				j++
			}
			j++
		}
		if j == len(data) {
			return "", errors.New("unterminated string")
		}
		var value string
		if err := json.Unmarshal(data[:j+1], &value); err != nil {
			return "", err
		}
		text.WriteString(strconv.Quote(value))
		data = data[j+1:]
	}
	return text.String(), nil
}

func decodeMongo(w http.ResponseWriter, r *http.Request, operation string) (mongoservice.Request, mongoAuthorization, string, string, bool) {
	var req mongoservice.Request
	var approval mongoAuthorization
	bad := func() (mongoservice.Request, mongoAuthorization, string, string, bool) {
		fail(w, 400, "invalid_request", "Invalid parameters for MongoDB operation")
		return req, approval, "", "", false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var fields map[string]json.RawMessage
	if !decode(w, r, &fields) {
		return req, approval, "", "", false
	}
	if fields == nil {
		return bad()
	}
	method, keys := mongoArguments(operation, fields["pipeline"] != nil)
	for k := range fields {
		if k != "request_id" && k != "confirm_warnings" && k != "submit_review" && !(k == "database" && operation != "databases") && !(k == "collection" && operation != "databases" && operation != "collections") && !slices.Contains(keys, k) {
			return bad()
		}
	}
	body, err := json.Marshal(fields)
	if err != nil || json.Unmarshal(body, &req) != nil || json.Unmarshal(body, &approval) != nil {
		return bad()
	}
	req.Operation = operation
	if header := r.Header.Get("Idempotency-Key"); header != "" {
		if approval.RequestID != "" && approval.RequestID != header {
			return bad()
		}
		approval.RequestID = header
	}
	if approval.RequestID != "" && (!req.IsWrite() || !validCreateRequestID(approval.RequestID)) {
		return bad()
	}
	if len(req.Database) > 128 || len(req.Collection) > 255 {
		return bad()
	}
	target := "db"
	if req.Database != "" {
		target += ".getSiblingDB(" + strconv.Quote(req.Database) + ")"
	}
	if req.Collection != "" {
		target += ".getCollection(" + strconv.Quote(req.Collection) + ")"
	}
	var args []string
	for _, k := range keys {
		if raw, ok := fields[k]; ok {
			part, err := mongoPolicyValue(raw)
			if err != nil {
				return bad()
			}
			args = append(args, k+":"+part)
		}
	}
	title := target + "." + method
	return req, approval, title + "(" + strings.Join(args, ",") + ")", title, true
}

// Compound workspace actions must also pass the filters on the underlying
// database actions (such as finding documents through the Schema sampler).
func mongoPolicyCommands(req mongoservice.Request, command, title string, masked bool) []string {
	target := "db.getSiblingDB(" + strconv.Quote(req.Database) + ")"
	coll := target + ".getCollection(" + strconv.Quote(req.Collection) + ")"
	commands := []string{command}
	filter := "{}"
	if len(req.Filter) > 0 {
		filter, _ = mongoPolicyValue(req.Filter) // decodeMongo already validated this operand
	}
	switch req.Operation {
	case "find":
		commands = append(commands, coll+".countDocuments("+filter+")")
	case "sample":
		commands = append(commands, coll+".find({})")
	case "metadata":
		commands = append(commands, target+".getCollectionInfos("+strconv.Quote(req.Collection)+")", coll+".getIndexes()", coll+".countDocuments({})", "db.adminCommand({connectionStatus:1,showPrivileges:true})")
	case "explain":
		method := ".find"
		if len(req.Pipeline) > 0 {
			method = ".aggregate"
		}
		commands = append(commands, coll+method+strings.TrimPrefix(command, title))
	}
	if masked && (req.Operation == "find" || req.Operation == "sample") {
		commands = append(commands, target+".getCollectionInfos("+strconv.Quote(req.Collection)+")")
	}
	return commands
}

func (v *Server) beginMongo(w http.ResponseWriter, r *http.Request, s *session) (context.Context, func(), bool) {
	select {
	case v.mongoSlots <- struct{}{}:
	default:
		fail(w, 429, "mongo_busy", "MongoDB workspace is busy")
		return nil, nil, false
	}
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil || s.grant.Check() != nil || len(s.mongoRequests) >= 4 {
		closed, busy := s.closed || s.ctx.Err() != nil, len(s.mongoRequests) >= 4
		s.mu.Unlock()
		<-v.mongoSlots
		switch {
		case closed:
			fail(w, 410, "session_closed", "Session is closed")
		case busy:
			fail(w, 429, "mongo_busy", "This MongoDB session is busy")
		default:
			fail(w, 403, "session_unavailable", "MongoDB session is unavailable")
		}
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(s.ctx, cancel)
	if s.mongoRequests == nil {
		s.mongoRequests = make(map[string]context.CancelFunc)
	}
	id := newID("mongo_")
	s.mongoRequests[id] = cancel
	s.workers.Add(1)
	s.grant.SetBusy(true)
	s.mu.Unlock()
	return ctx, func() {
		stop()
		cancel()
		s.mu.Lock()
		delete(s.mongoRequests, id)
		s.mu.Unlock()
		s.grant.SetBusy(false)
		<-v.mongoSlots
		s.workers.Done()
	}, true
}

func (s *session) mongoAccess(ctx context.Context) error {
	s.mu.Lock()
	closed := s.closed || s.ctx.Err() != nil
	s.mu.Unlock()
	if closed {
		return core.ErrClosed
	}
	if err := s.grant.Check(); err != nil {
		return err
	}
	return ctx.Err()
}

type mongoHTTPError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
}

func mongoFailure(g *core.Grant, err error, masked bool) (int, mongoHTTPError) {
	grantErr := g.Check()
	var policy *core.PolicyError
	var db *mongoservice.ServiceError
	// This outcome carries no database details. A revoked grant still needs
	// to distinguish an in-flight write from a request rejected on entry.
	if errors.As(err, &db) && db.Code == "write_outcome_unknown" {
		return 502, mongoHTTPError{db.Code, unknownMongoWrite().Error(), ""}
	}
	switch {
	case errors.Is(err, core.ErrAuditDisk):
		return 503, mongoHTTPError{"audit_persistence_failed", "The operation could not be audited. Check the database before repeating a write.", ""}
	case errors.As(err, &policy):
		return 403, mongoHTTPError{policy.Code, strings.ReplaceAll(policy.Code, "_", " "), ""}
	case errors.Is(err, core.ErrClosed):
		return 410, mongoHTTPError{"session_closed", "Session is closed", ""}
	case grantErr != nil:
		return 403, mongoHTTPError{"session_unavailable", grantErr.Error(), ""}
	case errors.Is(err, context.Canceled):
		return 409, mongoHTTPError{"cancelled", "MongoDB operation cancelled", ""}
	case errors.Is(err, context.DeadlineExceeded):
		return 408, mongoHTTPError{"timeout", "MongoDB operation timed out", ""}
	case errors.As(err, &db):
		status := 422
		switch db.Code {
		case "forbidden", "masking_restricted":
			status = 403
		case "not_found":
			status = 404
		case "conflict", "document_conflict", "cancelled", "duplicate_key", "idempotency_conflict", "write_in_progress", "write_committed", "write_request_expired":
			status = 409
		case "timeout":
			status = 408
		case "unavailable", "write_outcome_unknown":
			status = 502
		case "write_receipt_limit":
			status = 429
		case "result_too_large":
			status = 413
		}
		msg := core.BoundedAuditOutput(g.RedactCredentials(db.Message))
		if masked {
			switch db.Code {
			case "query_failed", "validation_failed", "duplicate_key", "invalid_id", "timeout":
				msg = hiddenDatabaseDiagnostic
			}
		}
		return status, mongoHTTPError{db.Code, msg, db.Field}
	default:
		return 503, mongoHTTPError{"unavailable", "MongoDB workspace operation unavailable", ""}
	}
}

// Keep display separate from the immutable policy request and its fingerprint.
func mongoAuditCommand(req mongoservice.Request, command, title string) string {
	operand := func(raw json.RawMessage) string {
		value, _ := mongoPolicyValue(raw) // already decoded by decodeMongo
		return value
	}
	selector := func() string { return "{\"_id\":{\"$eq\":" + operand(req.ID) + "}}" }
	switch req.Operation {
	case "preview":
		return "(preview) " + command
	case "insert":
		return title + "(" + operand(req.Document) + ")"
	case "replace":
		return title + "(" + selector() + ", " + operand(req.Document) + ")"
	case "update":
		return title + "(" + selector() + ", " + operand(req.Update) + ")"
	case "delete":
		return title + "(" + selector() + ")"
	default:
		return command
	}
}

// BSON strings and namespace identifiers are already quoted.
func mongoContainsCredential(g *core.Grant, text string) bool {
	for _, secret := range []string{g.Config.Password, g.Config.TLS.ClientKey} {
		if secret == "" {
			continue
		}
		quoted := strconv.Quote(secret)
		if strings.Contains(text, secret) || strings.Contains(text, quoted[1:len(quoted)-1]) {
			return true
		}
	}
	return false
}

func mongoAuditInput(g *core.Grant, req mongoservice.Request, command, title string) string {
	text := mongoAuditCommand(req, command, title)
	if mongoContainsCredential(g, text) || text != command && mongoContainsCredential(g, command) {
		return "[command contains a session credential]"
	}
	display, safe := dbconn.MongoAuditInput(text)
	if !safe {
		return display
	}
	// Core keeps just the first and last 62 characters of long inputs.
	// Preserve the operation and namespace when the method would disappear.
	if utf8.RuneCountInString(title) > 62 && utf8.RuneCountInString(display) >= 128 {
		method, _ := mongoArguments(req.Operation, len(req.Pipeline) != 0)
		if req.Operation == "preview" {
			method = "preview"
		}
		target := strconv.Quote(req.Database)
		if req.Collection != "" {
			target += "." + strconv.Quote(req.Collection)
		}
		display = method + " " + target + " · " + display
	}
	// Match the terminal's input budget without splitting a UTF-8 rune.
	const max = 100 * 1024
	if len(display) > max {
		n := max - len("... [truncated]")
		for !utf8.RuneStart(display[n]) {
			n--
		}
		display = display[:n] + "... [truncated]"
	}
	return display
}

func mongoPrompt(err error) bool {
	var policy *core.PolicyError
	return errors.As(err, &policy) && (policy.Code == "command_review_required" || policy.Code == "command_warning_confirmation_required")
}

func (v *Server) mongoWorkspace(w http.ResponseWriter, r *http.Request) {
	s := v.auth(w, r, false)
	if s == nil {
		return
	}
	if s.grant.Dialect() != dialect.MongoDB {
		fail(w, 409, "document_workspace_unavailable", "This session does not support document operations")
		return
	}
	operation := r.PathValue("operation")
	if !slices.Contains(mongoRoutes, operation) {
		fail(w, 404, "not_found", "Unknown MongoDB operation")
		return
	}
	if !s.grant.Permissions.Connect || s.mongo == nil {
		fail(w, 403, "session_unavailable", "MongoDB connection unavailable")
		return
	}
	ctx, done, ok := v.beginMongo(w, r, s)
	if !ok {
		return
	}
	defer done()
	req, approval, command, title, ok := decodeMongo(w, r, operation)
	if !ok {
		return
	}

	// Keep approval display and its immutable request fingerprint unchanged.
	digest := sha256.Sum256([]byte(command))
	auditTitle := s.grant.RedactCredentials(title)
	if auditTitle == title && mongoContainsCredential(s.grant, title) {
		auditTitle = "[command contains a session credential]"
	}
	if operation == "preview" {
		auditTitle += " (preview)"
	}
	summary := fmt.Sprintf("%s [%x]", auditTitle, digest[:12])
	started := time.Now()
	event := &core.ReplayEvent{Kind: "operation", Title: auditTitle}
	id, err := uuid.NewRandom()
	if err != nil {
		fail(w, 503, "audit_persistence_failed", "MongoDB operation could not be audited")
		return
	}
	audit := core.AuditRecord{ID: "mongo_" + id.String(), CommandID: id, SQL: summary, StartedAt: started, RiskClassified: true, Replay: event}
	persist := func(rec core.AuditRecord) error {
		auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		return v.provider.Record(auditCtx, s.grant, rec)
	}
	masked := s.grant.HasDataMasking()
	var result *mongoservice.Result
	var dispatched, reviewApproved, retry, reserved bool
	var writeErr error
	run := func() error {
		for _, candidate := range mongoPolicyCommands(req, command, title, masked) {
			decision, err := v.provider.AuthorizeCommand(ctx, s.grant, core.AuthorizationRequest{
				SQL: candidate, BatchSQL: summary, ReviewSQL: summary, SubmitReview: approval.SubmitReview, ConfirmWarnings: approval.ConfirmWarnings,
				OnReview: func(status core.ReviewStatus) {
					if status.State == "approved" {
						reviewApproved = true
					}
				},
			})
			if err != nil || decision.ACLID != "" && decision.RiskLevel >= audit.RiskLevel {
				audit.RiskLevel, audit.ACLID, audit.GroupID = decision.RiskLevel, decision.ACLID, decision.GroupID
			}
			if err != nil {
				return err
			}
		}
		if err := s.mongoAccess(ctx); err != nil {
			return err
		}
		if masked {
			if err := v.checkMongoMask(s.grant, &req); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if cap := v.opts.MaxRows; cap > 0 {
			pageSize := req.PageSize
			if pageSize == 0 {
				switch operation {
				case "find", "aggregate":
					pageSize = 25
				case "sample":
					pageSize = 20
				case "preview":
					pageSize = 5
				}
			}
			if pageSize > cap {
				req.PageSize = cap
			}
		}
		limit := v.opts.QueryTimeout
		if limit <= 0 || limit > time.Minute {
			limit = time.Minute
		}
		dbCtx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		if approval.RequestID != "" {
			receipt, err := s.reserveMongoWrite(dbCtx, approval.RequestID, digest)
			retry = receipt != nil
			if err != nil {
				return err
			}
			if retry {
				result = receipt.result
				if err := s.mongoAccess(ctx); err != nil {
					return unknownMongoWrite()
				}
				return nil
			}
			reserved = true
		}
		req.RedactDiagnostic = s.grant.RedactCredentials
		if masked {
			req.RedactDiagnostic = func(string) string { return hiddenDatabaseDiagnostic }
		}
		intent := audit
		intent.Output = "outcome unknown"
		intent.Replay = &core.ReplayEvent{Suppress: true}
		if err := persist(intent); err != nil {
			return errors.Join(core.ErrAuditDisk, err)
		}
		if err := core.StartReplay(v.provider, s.grant, &audit); err != nil {
			return errors.Join(core.ErrAuditDisk, err)
		}
		if err := s.mongoAccess(dbCtx); err != nil {
			return err
		}
		dispatched = true
		var err error
		result, err = mongoservice.Run(dbCtx, s.mongo, req)
		if req.IsWrite() {
			if result != nil {
				result.RequestID = approval.RequestID
			}
			err = mongoWriteError(err)
			writeErr = err
		}
		if err != nil {
			return err
		}
		if masked {
			if err := v.maskMongoDocuments(s.grant, result.Documents); err != nil {
				return err
			}
		}
		if err := s.mongoAccess(ctx); err != nil {
			if req.IsWrite() {
				return unknownMongoWrite()
			}
			return err
		}
		return nil
	}
	err = run()
	notExecuted := !dispatched || errors.Is(err, mongoservice.ErrNotExecuted)
	var status int
	var api mongoHTTPError
	var payload []byte
	if err == nil {
		payload, err = json.Marshal(result)
		if err == nil && v.opts.MaxResultBytes > 0 && len(payload) > v.opts.MaxResultBytes {
			if req.IsWrite() {
				err = &mongoservice.ServiceError{Code: "write_committed", Message: "The write was applied. The receipt exceeds the workspace limit; refresh the document."}
			} else {
				err = &mongoservice.ServiceError{Code: "result_too_large", Message: "MongoDB result exceeds the workspace limit."}
			}
		}
	}
	if err != nil {
		status, api = mongoFailure(s.grant, err, masked)
		// Server diagnostics can include document values, e.g. the conflicting unique key.
		event.Failure, audit.Error = api.Code, api.Code
		if notExecuted {
			audit.Error = "not executed: " + api.Code
		}
	} else {
		switch {
		case result.Plan != nil:
			audit.Output = "plan returned"
		case result.Affected != nil && (req.Operation == "update" || req.Operation == "replace"):
			audit.Output = fmt.Sprintf("matched=%d", *result.Affected)
		case result.Affected != nil:
			audit.Output = fmt.Sprintf("affected=%d", *result.Affected)
		default:
			audit.Output = fmt.Sprintf("returned=%d names=%d indexes=%d", len(result.Documents), len(result.Names), len(result.Indexes))
		}
		event.Detail = audit.Output
		if reviewApproved {
			event.Detail = "Review approved · " + event.Detail
		}
	}
	audit.FinishedAt = time.Now()
	var auditErr error
	if !retry && !mongoPrompt(err) {
		// Never expose operands when a masking rule denied the operation.
		blocked := notExecuted || api.Code == "masking_restricted" || api.Code == "forbidden"
		if !masked || !blocked {
			audit.SQL = mongoAuditInput(s.grant, req, command, title)
		}
		auditErr = persist(audit)
	}
	if reserved {
		receipt := result
		if auditErr != nil {
			receipt, writeErr = nil, core.ErrAuditDisk
		}
		s.finishMongoWrite(approval.RequestID, dispatched, receipt, writeErr)
	}
	if auditErr != nil {
		if req.IsWrite() && (result != nil || api.Code == "write_outcome_unknown" || api.Code == "write_committed") {
			fail(w, 503, "write_outcome_unknown", "The write receipt could not be delivered. Retry with the same request ID or verify the document.")
		} else {
			fail(w, 503, "audit_persistence_failed", "MongoDB result could not be audited.")
		}
		return
	}
	if status != 0 {
		writeJSON(w, status, map[string]any{"error": api})
		return
	}
	// A lock, revocation or client cancellation can arrive during durable audit.
	if err := s.mongoAccess(ctx); err != nil {
		if req.IsWrite() {
			err = unknownMongoWrite()
		}
		status, api = mongoFailure(s.grant, err, masked)
		failure := core.AuditRecord{Replay: &core.ReplayEvent{Kind: "operation", Title: event.Title, Failure: api.Code}, FinishedAt: time.Now()}
		if core.FinishReplay(v.provider, s.grant, failure) != nil && !req.IsWrite() {
			fail(w, 503, "audit_persistence_failed", "MongoDB result could not be audited")
			return
		}
		writeJSON(w, status, map[string]any{"error": api})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(payload)
}
