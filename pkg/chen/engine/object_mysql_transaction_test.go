package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jumpserver/koko/pkg/chen/core"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

func TestMySQLProcedureAttributeEditMode(t *testing.T) {
	native := sqlservice.ObjectCommands{NativeMySQLProcedure: true}
	err := objectPlanModeError("edit", native, true)
	if !errors.Is(err, errMySQLProcedureEditManual) || objectPlanAPIError(err).Code != "mysql_procedure_edit_requires_auto" {
		t.Fatalf("manual edit returned %v", err)
	}
	if objectPlanModeError("edit", native, false) != nil ||
		objectPlanModeError("invoke", native, true) != nil ||
		objectPlanModeError("edit", sqlservice.ObjectCommands{}, true) != nil {
		t.Fatal("automatic edit, invocation, and other products retain their own transaction rules")
	}
}

func TestMySQLFunctionCommentRequiresAutomaticMode(t *testing.T) {
	cmd := sqlservice.ObjectCommands{NativeMySQLFunction: true}
	if err := objectPlanModeError("edit", cmd, true); !errors.Is(err, errMySQLFunctionEditManual) || objectPlanAPIError(err).Code != "mysql_function_edit_requires_auto" {
		t.Fatalf("manual edit: %v", err)
	}
	if err := objectPlanModeError("edit", cmd, false); err != nil {
		t.Fatalf("automatic edit: %v", err)
	}
}

func TestMySQLProcedureCallKeepsImplicitCommitConfirmation(t *testing.T) {
	call := &execution{objectPlan: &objectPlan{req: sqlservice.ObjectPlanRequest{
		Action: "invoke", Ref: sqlservice.ObjectRef{Kind: sqlservice.ProcedureKind},
	}}}
	risk, _ := objectTransactionRisk(call, dialect.MySQL, sqlservice.Statement{Kind: "call"})
	if !risk {
		t.Fatal("manual CALL requires explicit confirmation before it can end the previous transaction")
	}
}

func TestMySQLFunctionSelectKeepsManualConfirmation(t *testing.T) {
	statement := sqlservice.Statement{Kind: "select", ReturnsRows: true, MayWrite: true}
	invoke := &execution{objectPlan: &objectPlan{
		req:      sqlservice.ObjectPlanRequest{Action: "invoke", Ref: sqlservice.ObjectRef{Kind: sqlservice.FunctionKind}},
		commands: sqlservice.ObjectCommands{NativeMySQLFunction: true},
	}}
	if implicit, control := objectTransactionRisk(invoke, dialect.MySQL, statement); !implicit || control {
		t.Fatalf("stored function invocation risk = %t, control = %t", implicit, control)
	}
}

type functionInvokePolicy struct {
	core.Provider
	auditErr error
	outcomes map[string]error
	review   func(core.AuthorizationRequest) (core.AuthorizationDecision, error)
}

func (p functionInvokePolicy) Record(context.Context, *core.Grant, core.AuditRecord) error {
	return p.auditErr
}

func (p functionInvokePolicy) Authorize(_ context.Context, _ *core.Grant, sql string) error {
	decision, ok := p.outcomes[sql]
	if !ok {
		return errors.New("unexpected command")
	}
	return decision
}

func (p functionInvokePolicy) AuthorizeCommand(_ context.Context, _ *core.Grant, req core.AuthorizationRequest) (core.AuthorizationDecision, error) {
	return p.review(req)
}

func TestMySQLFunctionInvocationRequiresCurrentCommandPolicy(t *testing.T) {
	const invocation = "SELECT `inventory`.`add_stock`(7)"
	review := &core.PolicyError{Code: "command_review_required", ACLID: "routine", GroupID: "operators"}
	const shown = "SELECT `inventory`.`add_stock`(***)"
	rejected := &core.PolicyError{Code: "command_review_rejected"}
	policy := functionInvokePolicy{outcomes: map[string]error{invocation: review, "COMMIT": nil}}
	policy.review = func(req core.AuthorizationRequest) (core.AuthorizationDecision, error) {
		if req.SQL != invocation || req.ReviewSQL != shown || !req.SubmitReview {
			t.Fatalf("unexpected function review request: %#v", req)
		}
		return core.AuthorizationDecision{}, rejected
	}
	server := Server{provider: policy}
	session := &session{grant: &core.Grant{}}
	ctx := context.Background()
	e := &execution{ctx: ctx, submitReview: true, objectPlan: &objectPlan{
		req: sqlservice.ObjectPlanRequest{Action: "invoke"},
		commands: sqlservice.ObjectCommands{NativeMySQLFunction: true, Steps: []sqlservice.ObjectStep{
			{SQL: shown, PolicySQL: invocation, ResultRole: "function_return"},
		}},
	}}
	if err := server.authorizeExecution(session, e, []string{invocation}, &core.AuditRecord{SQL: shown}); !errors.Is(err, rejected) {
		t.Fatalf("rejected function review returned %v", err)
	}
	approved, err := server.objectPolicies(ctx, session, []string{invocation, "COMMIT"})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.recheckObjectPolicies(ctx, session, approved, invocation, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	policy.outcomes[invocation] = &core.PolicyError{Code: "command_review_required", ACLID: "routine", GroupID: "supervisors"}
	if err := server.recheckObjectPolicies(ctx, session, approved, invocation, "COMMIT"); err == nil {
		t.Fatal("function invocation accepted a different review policy")
	}
	policy.outcomes[invocation] = review
	denied := &core.PolicyError{Code: "command_denied"}
	policy.outcomes["COMMIT"] = denied
	if err := server.recheckObjectPolicies(ctx, session, approved, invocation, "COMMIT"); !errors.Is(err, denied) {
		t.Fatalf("denied transaction boundary returned %v", err)
	}
	policy.outcomes["COMMIT"], policy.outcomes[invocation] = nil, denied
	if err := server.recheckObjectPolicies(ctx, session, approved, invocation); !errors.Is(err, denied) {
		t.Fatalf("denied function invocation returned %v", err)
	}
}

func TestCalculationTransactionRiskIsScopedToVerifiedIdlePlan(t *testing.T) {
	selection := sqlservice.Statement{Kind: "select", ReturnsRows: true, MayWrite: true}
	plan := &objectPlan{req: sqlservice.ObjectPlanRequest{Action: "invoke", Ref: sqlservice.ObjectRef{Kind: sqlservice.FunctionKind}}, commands: sqlservice.ObjectCommands{NativeMySQLFunction: true, VerifiedCalculation: true}, idleCalculation: true}
	e := &execution{objectPlan: plan}
	if risk, _ := objectTransactionRisk(e, dialect.MySQL, selection); risk {
		t.Fatal("verified idle native calculation required precommit")
	}
	for _, d := range []dialect.ID{dialect.MariaDB, dialect.OceanBaseMySQL} {
		if risk, _ := objectTransactionRisk(e, d, selection); !risk {
			t.Fatal("compatible product acquired native exception")
		}
	}
	plan.idleCalculation = false
	if risk, _ := objectTransactionRisk(e, dialect.MySQL, selection); !risk {
		t.Fatal("active or unknown transaction lost protection")
	}
	plan.idleCalculation = true
	plan.commands.VerifiedCalculation = false
	if risk, _ := objectTransactionRisk(e, dialect.MySQL, selection); !risk {
		t.Fatal("unknown body acquired exception")
	}
}

func TestConsoleExclusiveAdmission(t *testing.T) {
	for _, status := range []string{"queued", "running", "waiting_review", "succeeded", "failed", "canceled", "unknown"} {
		for _, activeExclusive := range []bool{false, true} {
			c := &console{requests: map[string]*execution{"first": {exclusive: activeExclusive, view: ExecutionView{Status: status}}}}
			for _, newExclusive := range []bool{false, true} {
				want := !terminal(status) && (newExclusive || activeExclusive)
				if got := c.executionConflictLocked(newExclusive); got != want {
					t.Errorf("%s active=%t new=%t conflict=%t want %t", status, activeExclusive, newExclusive, got, want)
				}
			}
		}
	}
}

func TestMySQLConsoleGuardedRelease(t *testing.T) {
	dsn := os.Getenv("KOKO_MYSQL_CALCULATION_TEST_DSN")
	if dsn == "" {
		t.Skip("set KOKO_MYSQL_CALCULATION_TEST_DSN to an isolated native 8.4 database")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal("invalid isolated MySQL DSN")
	}
	defer db.Close()
	v := &Server{provider: &functionInvokePolicy{}, sessions: map[[32]byte]*session{}}
	s := &session{id: "test", ctx: context.Background(), grant: &core.Grant{Config: core.ConnectionConfig{Dialect: "mysql"}}, consoles: map[string]*console{}}
	v.sessions[tokenKey("local-test")] = s
	newConsole := func(id string) *console {
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		c := &console{id: id, conn: conn, ctx: ctx, cancel: cancel, requests: map[string]*execution{}}
		c.transaction.Store(&TransactionView{State: "idle", Revision: 3, Supported: true})
		s.consoles[id] = c
		t.Cleanup(func() { cancel(); conn.Close() })
		return c
	}
	del := func(c *console, revision string, want int, code string) {
		t.Helper()
		r := httptest.NewRequest("DELETE", apiPath+"/consoles/"+c.id+"?transaction_revision="+revision, nil)
		r.Header.Set("Authorization", "Bearer local-test")
		r.SetPathValue("cid", c.id)
		w := httptest.NewRecorder()
		v.deleteConsole(w, r)
		if w.Code != want {
			t.Fatalf("guarded release: got %d %s want %d", w.Code, w.Body.String(), want)
		}
		if code != "" {
			var result struct {
				Error APIError `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Error.Code != code {
				t.Fatalf("want %s got %s", code, w.Body.String())
			}
			if s.consoles[c.id] != c || c.closed.Load() {
				t.Fatal("failed close discarded original console")
			}
		}
	}
	c := newConsole("pinned")
	v.provider = functionInvokePolicy{auditErr: errors.New("fixture recorder unavailable")}
	del(c, "3", 503, "audit_persistence_failed")
	v.provider = functionInvokePolicy{}
	del(c, "2", 409, "transaction_changed")
	c.requests["active"] = &execution{view: ExecutionView{Status: "running"}}
	del(c, "3", 409, "console_busy")
	delete(c.requests, "active")
	exec := func(command string) {
		t.Helper()
		if _, err := c.conn.ExecContext(context.Background(), command); err != nil {
			t.Fatal(err)
		}
	}
	exec("START TRANSACTION")
	del(c, "3", 409, "transaction_pending")
	exec("ROLLBACK")
	del(c, "3", 204, "")
	s.workers.Wait()
	if s.consoles[c.id] != nil || !c.closed.Load() {
		t.Fatal("confirmed idle connection was not released")
	}
	policy := &functionInvokePolicy{outcomes: map[string]error{"ROLLBACK": &core.PolicyError{Code: "command_denied"}}}
	policy.review = func(core.AuthorizationRequest) (core.AuthorizationDecision, error) {
		return core.AuthorizationDecision{}, nil
	}
	v.provider = policy
	rollback := func() *execution {
		return &execution{ctx: context.Background(), transactionAction: "rollback", sql: "ROLLBACK"}
	}
	manual := newConsole("manual")
	manual.manual = true
	execution := rollback()
	if err := v.beginManualTransaction(s, manual, execution); err != nil {
		t.Fatal(err)
	}
	if err := v.transactionAction(s, manual, execution, &core.AuditRecord{}); err == nil || manual.manualTx == nil || manual.lost.Load() {
		t.Fatal("a denied rollback must keep the original transaction available")
	}
	if state, err := editTransactionState(context.Background(), manual, dialect.MySQL); err != nil || state != editTxActive {
		t.Fatalf("after denial: %s %v", state, err)
	}
	policy.outcomes["ROLLBACK"] = nil
	if err := v.transactionAction(s, manual, execution, &core.AuditRecord{}); err != nil || execution.snapshot().Transaction.Outcome != "rolled_back" {
		t.Fatalf("explicit rollback receipt: %v", err)
	}
	lost := newConsole("outcome-unknown")
	lost.manual = true
	execution = rollback()
	if err := v.beginManualTransaction(s, lost, execution); err != nil {
		t.Fatal(err)
	}
	revision := lost.transaction.Load().Revision
	// Dispose this test's own pinned transport before attempting rollback.
	closeConsoleConnection(lost.conn)
	del(lost, strconv.FormatUint(revision, 10), 409, "transaction_pending")
	var api *APIError
	if err := v.finishManualTransaction(s, lost, execution, false); !errors.As(err, &api) || api.Code != "transaction_outcome_unknown" || execution.snapshot().Transaction.Outcome != "unknown" || !lost.lost.Load() {
		t.Fatalf("unconfirmed rollback must retain the original unknown outcome: %v", err)
	}
	del(lost, strconv.FormatUint(revision, 10), 409, "connection_lost")
}

func TestExclusiveRequestRetryAndConflict(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &console{id: "original", ctx: ctx, queue: make(chan *execution, 8), requests: map[string]*execution{}}
	s := &session{ctx: ctx, grant: &core.Grant{}, consoles: map[string]*console{c.id: c}, executions: map[string]*execution{}}
	server := &Server{}
	req := executionRequest{SQL: "SELECT 7", RequestID: "first", Exclusive: true}
	submit := func(request executionRequest, want int, code string) {
		t.Helper()
		w := httptest.NewRecorder()
		server.admitExecution(w, s, c, request, executionIntent{})
		if w.Code != want || code != "" && !strings.Contains(w.Body.String(), code) {
			t.Fatalf("got %d %s", w.Code, w.Body.String())
		}
	}
	submit(req, 202, "")
	submit(req, 202, "")
	if len(c.queue) != 1 {
		t.Fatal("idempotent request was sent twice")
	}
	req.RequestID = "second"
	submit(req, 409, "console_busy")
	req.Exclusive = false
	submit(req, 409, "console_busy")
	if len(c.queue) != 1 {
		t.Fatal("a second operation was queued on the same editor console")
	}
}
