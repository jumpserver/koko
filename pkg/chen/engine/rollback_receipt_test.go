package engine

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jumpserver/koko/pkg/chen/core"
)

// Receipt queries must never commit or roll back a physical transaction.
type receiptTestTx struct{ driver.Tx }

func TestRollbackReceiptContract(t *testing.T) {
	ctx := context.Background()
	c := &console{id: "original", ctx: ctx, manual: true, manualTx: receiptTestTx{}, queue: make(chan *execution, 2), requests: map[string]*execution{}}
	s := &session{id: "session", ctx: ctx, grant: &core.Grant{}, consoles: map[string]*console{c.id: c}, executions: map[string]*execution{}}
	v := &Server{provider: functionInvokePolicy{}, sessions: map[[32]byte]*session{tokenKey("fixture"): s}}
	c.transaction.Store(&TransactionView{Manual: true, State: "active", Supported: true, Revision: 3})
	handler := v.Handler()
	read := func(path, token string, status int, fragment string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, apiPath+path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s must not cache a receipt", path)
		}
		if w.Code != status || !strings.Contains(w.Body.String(), fragment) {
			t.Fatalf("GET %s: got %d %s, want %d containing %s", path, w.Code, w.Body.String(), status, fragment)
		}
	}
	const receipt = "/consoles/original/rollback-receipt?request_id=close&transaction_revision=3"
	read("/sessions/session", "fixture", 200, `"exclusive_execution":true`)
	read(receipt, "different", 401, "unauthorized")
	read(strings.Replace(receipt, "/original/", "/different/", 1), "fixture", 404, "not_found")
	read(strings.TrimSuffix(receipt, "3")+"0", "fixture", 400, "invalid_transaction_action")
	v.provider = functionInvokePolicy{auditErr: errors.New("unavailable")}
	read(receipt, "fixture", 503, "audit_persistence_failed")
	v.provider = functionInvokePolicy{}
	read(receipt, "fixture", 200, `"not_received":true`)
	read(strings.TrimSuffix(receipt, "3")+"2", "fixture", 409, "transaction_changed")
	c.manualTx = nil
	read(receipt, "fixture", 409, "transaction_changed")
	c.manualTx = receiptTestTx{}
	if len(c.requests) != 0 || len(c.queue) != 0 {
		t.Fatal("receipt lookup submitted work")
	}

	// A delayed submission and the user's explicit retry share one identity.
	submit := func() {
		t.Helper()
		w := httptest.NewRecorder()
		v.admitExecution(w, s, c, executionRequest{RequestID: "close", TransactionAction: "rollback", TransactionRevision: 3, Exclusive: true}, executionIntent{})
		if w.Code != 202 {
			t.Fatalf("rollback submission: %d %s", w.Code, w.Body.String())
		}
	}
	submit()
	submit()
	if len(c.queue) != 1 {
		t.Fatal("duplicate rollback was enqueued")
	}
	e := <-c.queue
	defer e.cancel()
	// The worker holds the connection while waiting for an explicit decision.
	c.mu.Lock()
	e.view.Status = "waiting_review"
	e.view.Confirmation = &ExecutionConfirmation{ID: "approval", Kind: "review", SQL: "ROLLBACK"}
	read(receipt, "fixture", 200, `"id":"approval"`)
	read(strings.Replace(receipt, "request_id=close", "request_id=other", 1), "fixture", 409, "console_busy")
	read(strings.TrimSuffix(receipt, "3")+"2", "fixture", 409, "idempotency_conflict")
	e.view.Confirmation = nil
	c.mu.Unlock()
	read(receipt, "fixture", 200, `"execution":{`)
	read(receipt, "fixture", 200, e.view.ID)
	read(strings.Replace(receipt, "request_id=close", "request_id=other", 1), "fixture", 409, "console_busy")
	read(strings.TrimSuffix(receipt, "3")+"2", "fixture", 409, "idempotency_conflict")
	c.requests["query"] = &execution{view: ExecutionView{ConsoleID: c.id, Status: "succeeded"}}
	read(strings.Replace(receipt, "request_id=close", "request_id=query", 1), "fixture", 409, "idempotency_conflict")
	e.view.Status = "succeeded"
	e.view.Transaction = &TransactionOutcome{TransactionView: TransactionView{State: "idle", Revision: 4}, Action: "rollback", Outcome: "rolled_back"}
	c.manualTx = nil
	c.transaction.Store(&e.view.Transaction.TransactionView)
	read(receipt, "fixture", 200, `"outcome":"rolled_back"`)
	c.lost.Store(true)
	read(receipt, "fixture", 409, "connection_lost")
}

func TestSessionExclusiveExecutionOptional(t *testing.T) {
	// A new consumer reading a response from an older server sees no capability.
	var old SessionView
	if err := json.Unmarshal([]byte(`{"id":"old"}`), &old); err != nil || old.ExclusiveExecution {
		t.Fatal("an old response advertised exclusive execution")
	}
	b, err := json.Marshal(old)
	if err != nil || strings.Contains(string(b), "exclusive_execution") {
		t.Fatal("an unset capability must be omitted")
	}
}

func executionTestResponse(handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, apiPath+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer fixture")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func TestExecutionHTTPCompatibilityAndConsoleBinding(t *testing.T) {
	ctx := context.Background()
	query := &console{id: "query", ctx: ctx, queue: make(chan *execution, 2), requests: map[string]*execution{}}
	bound := &console{id: "bound", ctx: ctx, queue: make(chan *execution, 2), requests: map[string]*execution{}}
	s := &session{id: "session", ctx: ctx, grant: &core.Grant{}, consoles: map[string]*console{query.id: query, bound.id: bound}, executions: map[string]*execution{}}
	handler := (&Server{provider: functionInvokePolicy{}, sessions: map[[32]byte]*session{tokenKey("fixture"): s}}).Handler()
	// The same client request ID is scoped to the addressed console.
	for _, tc := range []struct {
		console   *console
		body      string
		sql       string
		exclusive bool
	}{
		{query, `{"sql":"SELECT 1","request_id":"shared","submit_review":false,"confirm_warnings":false}`, "SELECT 1", false},
		{bound, `{"sql":"SELECT 2","request_id":"shared","exclusive":true}`, "SELECT 2", true},
	} {
		for attempt := 0; attempt < 2; attempt++ {
			w := executionTestResponse(handler, http.MethodPost, "/consoles/"+tc.console.id+"/executions", tc.body)
			var got ExecutionView
			if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ConsoleID != tc.console.id || got.ID != tc.console.requests["shared"].view.ID {
				t.Fatalf("admission to %s: %d %s", tc.console.id, w.Code, w.Body.String())
			}
		}
		if len(tc.console.queue) != 1 {
			t.Fatalf("%s queued %d executions", tc.console.id, len(tc.console.queue))
		}
		e := <-tc.console.queue
		t.Cleanup(e.cancel)
		if e.sql != tc.sql || e.exclusive != tc.exclusive || s.executions[e.view.ID] != e {
			t.Fatalf("%s received a different query or admission policy", tc.console.id)
		}
	}
	if query.requests["shared"] == bound.requests["shared"] || len(s.executions) != 2 {
		t.Fatal("independent and bound console executions shared an identity")
	}
	w := executionTestResponse(handler, http.MethodPost, "/consoles/bound/executions", `{"sql":"SELECT 3","request_id":"second"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "console_busy") {
		t.Fatalf("nonexclusive submission beside an exclusive execution: %d %s", w.Code, w.Body.String())
	}
}

func TestPostgreSQLRollbackReceiptHTTP(t *testing.T) {
	dsn := os.Getenv("KOKO_CATALOG_PG_TEST_DSN")
	if dsn == "" {
		t.Skip("set KOKO_CATALOG_PG_TEST_DSN to a disposable PostgreSQL database")
	}
	ctx := t.Context()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL test configuration")
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "CREATE TEMP TABLE close_receipt_test (n integer)"); err != nil {
		t.Fatal(err)
	}
	c := &console{id: "bound", ctx: ctx, conn: conn, manual: true, queue: make(chan *execution, 1), requests: map[string]*execution{}}
	s := &session{id: "session", ctx: ctx, grant: &core.Grant{Config: core.ConnectionConfig{Dialect: "postgresql"}}, consoles: map[string]*console{c.id: c}, executions: map[string]*execution{}}
	policy := functionInvokePolicy{outcomes: map[string]error{"ROLLBACK": nil}, review: func(core.AuthorizationRequest) (core.AuthorizationDecision, error) {
		return core.AuthorizationDecision{}, nil
	}}
	v := &Server{opts: Options{StateDir: t.TempDir()}, provider: policy, sessions: map[[32]byte]*session{tokenKey("fixture"): s}}
	handler := v.Handler()
	if err := v.beginManualTransaction(s, c, &execution{ctx: ctx}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "INSERT INTO close_receipt_test VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	revision := strconv.FormatUint(c.transaction.Load().Revision, 10)
	path := "/consoles/bound/rollback-receipt?request_id=close&transaction_revision=" + revision
	body := `{"request_id":"close","transaction_action":"rollback","transaction_revision":` + revision + `,"exclusive":true}`
	w := executionTestResponse(handler, http.MethodGet, path, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"not_received":true`) {
		t.Fatalf("pre-submission receipt: %d %s", w.Code, w.Body.String())
	}
	count := func(want int) {
		t.Helper()
		var got int
		if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM close_receipt_test").Scan(&got); err != nil || got != want {
			t.Fatalf("pinned connection count = %d, want %d, error %v", got, want, err)
		}
	}
	count(1)
	w = executionTestResponse(handler, http.MethodPost, "/consoles/bound/executions", body)
	if w.Code != http.StatusAccepted || len(c.queue) != 1 {
		t.Fatalf("rollback admission: %d %s", w.Code, w.Body.String())
	}
	e := <-c.queue
	v.run(s, c, e)
	w = executionTestResponse(handler, http.MethodGet, path, "")
	var receipt struct {
		Execution ExecutionView `json:"execution"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.Execution.ID != e.view.ID || receipt.Execution.Status != "succeeded" || receipt.Execution.Transaction == nil || receipt.Execution.Transaction.Outcome != "rolled_back" {
		t.Fatalf("post-rollback receipt: %d %s", w.Code, w.Body.String())
	}
	count(0)
	w = executionTestResponse(handler, http.MethodPost, "/consoles/bound/executions", body)
	if w.Code != http.StatusAccepted || len(c.queue) != 0 || !strings.Contains(w.Body.String(), e.view.ID) {
		t.Fatalf("late retry submitted another rollback: %d %s", w.Code, w.Body.String())
	}
}
