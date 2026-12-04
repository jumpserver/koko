package handler

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/commandcontrol"
	"github.com/jumpserver/koko/tools/usql/metacmd"
	"github.com/xo/dburl"
	"github.com/xo/usql/drivers"
	"github.com/xo/usql/env"
	"github.com/xo/usql/rline"
	"github.com/xo/usql/stmt"
)

type testExecute func(context.Context, commandcontrol.Request, func(context.Context) error) error

func (f testExecute) Closed() bool                      { return false }
func (f testExecute) Ready(context.Context, bool) error { return nil }

func (f testExecute) Execute(ctx context.Context, req commandcontrol.Request, run func(context.Context) error) error {
	return f(ctx, req, run)
}

type executionAudit chan commandcontrol.Result

func (executionAudit) Authorize(_ context.Context, req commandcontrol.Request) (commandcontrol.Decision, error) {
	return commandcontrol.Decision{ID: req.ID, Action: commandcontrol.Allow}, nil
}

func (a executionAudit) Report(_ context.Context, result commandcontrol.Result) error {
	a <- result
	return nil
}

func TestManagedAffectedRowCount(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	parent, child := net.Pipe()
	audit := make(executionAudit, 1)
	go func() { _ = commandcontrol.Serve(ctx, parent, audit) }()
	client, err := commandcontrol.NewClient(ctx, child, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, driverName := range []string{"clickhouse", "sqlserver"} {
		h, _ := openSessionHandler(t, driverName)
		h.control = client
		if err := h.Execute(ctx, io.Discard, metacmd.Option{}, "INSERT", "INSERT INTO records VALUES (1)", false); err != nil {
			t.Fatal(err)
		}
		select {
		case result := <-audit:
			n := result.RowsAffected
			if result.Status != commandcontrol.Succeeded || (n == nil) != (driverName == "clickhouse") || n != nil && *n != 0 {
				t.Fatalf("%s reported an unexpected result: %+v", driverName, result)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestManagedSQLBeforeDriver(t *testing.T) {
	h, _ := openSessionHandler(t, "sqlserver")
	if err := env.Set("test_database", "blocked"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Unset("test_database"); err != nil {
			t.Error(err)
		}
	})
	lines := []string{"USE allowed;", "  USE", " :test_database; USE queued;"}
	h.l.(*rline.Rline).N = func() ([]rune, error) {
		if len(lines) == 0 {
			return nil, io.EOF
		}
		line := lines[0]
		lines = lines[1:]
		return []rune(line), nil
	}
	var requests []commandcontrol.Request
	h.control = testExecute(func(ctx context.Context, req commandcontrol.Request, run func(context.Context) error) error {
		requests = append(requests, req)
		if strings.Contains(req.Command, "blocked") {
			return commandcontrol.ErrDenied
		}
		return run(ctx)
	})
	if err := h.Run(); !errors.Is(err, commandcontrol.ErrDenied) {
		t.Fatalf("expected policy denial, got %v", err)
	}
	if len(requests) != 2 || requests[1].Command != "USE\n blocked;" || requests[1].Raw != "  USE\n :test_database; USE queued;" {
		t.Fatalf("unexpected authorization requests: %#v", requests)
	}
	var database string
	var spid int64
	if err := h.DB().QueryRow("SELECT DB_NAME(), @@SPID").Scan(&database, &spid); err != nil || database != "allowed" {
		t.Fatalf("driver database = %q, err = %v", database, err)
	}
}

func TestManagedClientRestrictions(t *testing.T) {
	h, _ := openSessionHandler(t, "sqlserver")
	h.control = testExecute(func(ctx context.Context, req commandcontrol.Request, run func(context.Context) error) error {
		if !req.Blocked || req.Raw != "" || req.Command != commandcontrol.LocalRejection(req.Kind).Command {
			t.Fatalf("unexpected request %q", req.Command)
		}
		return run(ctx)
	})
	ran := false
	runner := metacmd.RunnerFunc(func(metacmd.Handler) (metacmd.Option, error) {
		ran = true
		return metacmd.Option{}, nil
	})
	if _, err := h.runMeta("connect", stmt.DecodeParams(" postgres://other-host/db"), runner); !errors.Is(err, errManagedCommand) || ran {
		t.Fatal("managed reconnect reached the client")
	}
	if err := h.Execute(t.Context(), io.Discard, metacmd.Option{Exec: metacmd.ExecExec}, "SELECT", "SELECT 1", false); !errors.Is(err, errManagedCommand) {
		t.Fatalf("unexpected generated-query result: %v", err)
	}
}

func TestOversizeDriverInput(t *testing.T) {
	h, _ := openSessionHandler(t, "sqlserver")
	db := strings.Repeat("x", commandcontrol.MaxCommandBytes)
	line := "USE " + db + ";"
	h.l.(*rline.Rline).N = func() ([]rune, error) {
		if line == "" {
			return nil, io.EOF
		}
		input := []rune(line)
		line = ""
		return input, nil
	}
	calls := 0
	h.control = testExecute(func(ctx context.Context, req commandcontrol.Request, run func(context.Context) error) error {
		calls++
		if !req.Oversized || req.Raw != "" || req.Command != "" {
			t.Fatal("observer received oversized input text")
		}
		return run(ctx)
	})
	if err := h.Run(); !errors.Is(err, errCommandTooLong) {
		t.Fatalf("Run() = %v", err)
	}
	var got string
	var id int64
	if err := h.DB().QueryRow("SELECT DB_NAME(), @@SPID").Scan(&got, &id); err != nil || got != "master" || calls != 1 {
		t.Fatal("unexpected database execution")
	}
}

func TestCanceledApprovalStopsReading(t *testing.T) {
	h, _ := openSessionHandler(t, "sqlserver")
	read := false
	h.l.(*rline.Rline).N = func() ([]rune, error) {
		if read {
			t.Fatal("session read another line after approval cancellation")
		}
		read = true
		return []rune("USE blocked;"), nil
	}
	h.control = testExecute(func(context.Context, commandcontrol.Request, func(context.Context) error) error {
		return commandcontrol.ErrSessionCanceled
	})
	if err := h.Run(); !errors.Is(err, commandcontrol.ErrSessionCanceled) {
		t.Fatalf("expected canceled session, got %v", err)
	}
}

func TestCanceledCommandsReturnToPromptSilently(t *testing.T) {
	h, _ := openSessionHandler(t, "sqlserver")
	terminal := h.l.(*rline.Rline)
	var output strings.Builder
	terminal.Err = &output
	lines := []string{"SELECT 1; SELECT 2;", `\drivers`, `\unknown`}
	terminal.N = func() ([]rune, error) {
		if len(lines) == 0 {
			return nil, io.EOF
		}
		line := lines[0]
		lines = lines[1:]
		return []rune(line), nil
	}
	var calls int
	h.control = testExecute(func(context.Context, commandcontrol.Request, func(context.Context) error) error {
		calls++
		return commandcontrol.ErrCommandCanceled
	})
	if err := h.Run(); err != nil || calls != 3 || output.Len() != 0 {
		t.Fatalf("got %d requests, stderr %q, error %v", calls, output.String(), err)
	}
}

func TestManagedExplicitTransactionSpansRequests(t *testing.T) {
	h, _ := openSessionHandler(t, "sqlserver")
	h.control = testExecute(func(ctx context.Context, _ commandcontrol.Request, run func(context.Context) error) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		return run(ctx)
	})
	for _, name := range []string{"begin", "commit"} {
		runner, err := metacmd.Decode(name, stmt.DecodeParams(""))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.runMeta(name, stmt.DecodeParams(""), runner); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, test := range []struct {
		command string
		depth   uint
	}{
		{"BEGIN TRANSACTION", 1}, {"SAVE TRANSACTION s", 1}, {"ROLLBACK TRANSACTION s", 1}, {"COMMIT", 0},
	} {
		if err := h.Execute(t.Context(), io.Discard, metacmd.Option{}, test.command, test.command+";", false); err != nil || h.rawTransactions != test.depth {
			t.Fatalf("%s depth %d, err %v", test.command, h.rawTransactions, err)
		}
	}
}

func TestManagedMetadataAuthorization(t *testing.T) {
	h, _ := openSessionHandler(t, "sqlserver")
	var output strings.Builder
	h.l.(*rline.Rline).Out = &output
	requests := 0
	h.control = testExecute(func(ctx context.Context, req commandcontrol.Request, run func(context.Context) error) error {
		requests++
		if req.Kind != commandcontrol.KindSQL || req.Raw != `\d dbo.orders` ||
			!strings.Contains(req.Command, "FROM information_schema.columns WHERE table_schema LIKE 'dbo' AND table_name LIKE 'orders'") {
			t.Fatalf("unexpected request %#v", req)
		}
		if requests == 1 {
			return commandcontrol.ErrDenied
		}
		return run(ctx)
	})
	for _, want := range []error{commandcontrol.ErrDenied, nil} {
		params := stmt.DecodeParams(" dbo.orders")
		runner, err := metacmd.Decode("d", params)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.runMeta("d", params, runner); !errors.Is(err, want) {
			t.Fatalf("describe result %v", err)
		}
		if (output.Len() == 0) != (want != nil) {
			t.Fatalf("unexpected describe output: %q", output.String())
		}
	}
	if _, err := h.MetadataWriter(t.Context()); !errors.Is(err, errManagedCommand) {
		t.Fatalf("generic metadata writer: %v", err)
	}
	for _, name := range []string{"postgres", "mysql", "oceanbase", "sqlserver", "oracle", "oboracle", "dameng", "db2", "clickhouse"} {
		for _, kind := range []string{"d", "dt", "dv", "dn"} {
			if q := managedMetadataQuery(name, kind, "orders*"); !strings.HasPrefix(q, "SELECT ") ||
				!strings.Contains(strings.ToLower(q), "orders%") {
				t.Fatalf("%s %s: %q", name, kind, q)
			}
		}
	}
	for _, param := range []string{"a b", "a'b", ":name", "a;b", "`name`"} {
		if q := managedMetadataQuery("postgres", "dt", param); q != "" {
			t.Fatalf("accepted metadata pattern %q", param)
		}
	}
}

func TestManagedTransactionDialects(t *testing.T) {
	tests := []struct{ driver, begin, retain, end string }{
		{"postgres", "BEGIN READ ONLY", "COMMIT AND CHAIN", "END TRANSACTION"},
		{"mysql", "SET @@session.autocommit = 0", "COMMIT", "SET AUTOCOMMIT=ON"},
		{"oceanbase", "START TRANSACTION READ ONLY", "ROLLBACK TO SAVEPOINT s", "COMMIT WORK"},
		{"oracle", "SET TRANSACTION READ ONLY", "ROLLBACK TO s", "ROLLBACK"},
		{"oboracle", "SET TRANSACTION READ WRITE", "SAVEPOINT s", "COMMIT"},
		{"dameng", "SAVEPOINT s", "ROLLBACK TO s", "COMMIT"},
		{"db2", "SAVEPOINT s ON ROLLBACK RETAIN CURSORS", "ROLLBACK TO SAVEPOINT s", "ROLLBACK WORK"},
		{"clickhouse", "BEGIN TRANSACTION", "SELECT 1", "COMMIT"},
		{"sqlserver", "SET IMPLICIT_TRANSACTIONS ON", "SELECT * FROM t", "SET IMPLICIT_TRANSACTIONS OFF"},
	}
	for _, tc := range tests {
		h := Handler{u: &dburl.URL{Driver: tc.driver}}
		for i, sql := range []string{tc.begin, tc.retain, tc.end} {
			prefix, _ := drivers.QueryExecType(stmt.FindPrefix(sql, false, false, true), sql)
			h.trackTransaction(prefix, sql+";")
			if i == 2 && tc.driver == "sqlserver" {
				if h.rawTransactions == 0 {
					t.Fatal("implicit SQL Server transaction was released before commit")
				}
				h.trackTransaction("COMMIT", "COMMIT")
			}
			if (h.rawTransactions != 0 || h.implicitTransactions) != (i < 2) {
				t.Fatalf("%s %q: depth %d, implicit %v", tc.driver, sql, h.rawTransactions, h.implicitTransactions)
			}
		}
	}
}

func TestManagedAuditErrorSummary(t *testing.T) {
	for _, tc := range []struct{ message, want string }{
		{"mysql: 1062: Duplicate entry 'private' for key 'secret'", "mysql: 1062: Duplicate entry '####' for key '####'"},
		{"private\nsecret", "Database command failed; details omitted"},
	} {
		if got := auditErrorSummary(errors.New(tc.message)); got != tc.want {
			t.Fatalf("summary = %q", got)
		}
	}
}

func TestManagedPostgresSwitchPinsNewConnection(t *testing.T) {
	h, _ := openSessionHandler(t, "postgres")
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h.control = testExecute(func(ctx context.Context, _ commandcontrol.Request, run func(context.Context) error) error {
		return run(ctx)
	})
	if err := h.Open(t.Context(), "postgres://localhost/master"); err != nil {
		t.Fatal(err)
	}
	previous := h.conn
	params := stmt.DecodeParams(" next")
	runner, err := metacmd.Decode("c", params)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.runMeta("c", params, runner); err != nil {
		t.Fatal(err)
	}
	if previous == nil || h.conn == nil || previous == h.conn || h.DB() != h.conn || h.u.Path != "/next" {
		t.Fatal("database switch did not install a dedicated connection")
	}
	if err := previous.PingContext(t.Context()); !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("previous connection: %v", err)
	}
}
