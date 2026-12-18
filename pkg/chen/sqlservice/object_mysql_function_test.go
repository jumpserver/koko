package sqlservice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/chen/dialect"
)

func TestMySQLFunctionSourceEditor(t *testing.T) {
	profile := MySQLObjectProfile{Product: dialect.MySQL, nativeMySQL: true, fields: map[string]bool{
		"ROUTINES.ROUTINE_SCHEMA": true, "ROUTINES.ROUTINE_NAME": true, "ROUTINES.ROUTINE_TYPE": true,
	}}
	caps := CatalogCapabilities{Collections: map[string]CatalogCollection{}}
	profile.addCollections(&caps)
	actions := caps.Collections["routine"].Actions
	if !slices.Contains(actions, "functionSourceEditor") || !slices.Contains(actions, "procedureSourceEditor") ||
		!slices.Contains(profile.Actions(FunctionKind), "sourceEditor") || slices.Contains(profile.Actions(FunctionKind), "edit") ||
		!slices.Contains(profile.Actions(ProcedureKind), "edit") {
		t.Fatalf("unexpected native routine actions: %v", actions)
	}
	compatible := profile
	compatible.nativeMySQL = false
	compatible.addCollections(&caps)
	if slices.Contains(caps.Collections["routine"].Actions, "functionSourceEditor") ||
		slices.Contains(compatible.Actions(FunctionKind), "sourceEditor") || !slices.Contains(compatible.Actions(FunctionKind), "edit") {
		t.Fatal("the function editor changed an unverified product's capabilities")
	}
	opts := AnalyzeOptions{MySQLVersion: 80400}
	ref := ObjectRef{Database: "editorqa", Schema: "editorqa", Kind: FunctionKind}
	const source = "CREATE FUNCTION `editorqa`.`核算值`(n INT) RETURNS INT DETERMINISTIC BEGIN DECLARE total INT; SET total=n+12; RETURN total; END"
	h, err := mysqlObjectHeader(source, ref, opts)
	if err != nil || h.name != "核算值" {
		t.Fatalf("function identity: %q, %v", h.name, err)
	}
	for _, s := range []string{
		"CREATE FUNCTION `核算值`(n INT) RETURNS INT RETURN n",
		"CREATE FUNCTION `otherqa`.`核算值`(n INT) RETURNS INT RETURN n",
		"CREATE PROCEDURE `editorqa`.`核算值`() SELECT 1",
	} {
		if _, err := mysqlObjectHeader(s, ref, opts); err == nil {
			t.Fatal("a new function must match the kind and its selected schema")
		}
	}
	ref.Name = h.name
	cmds := ObjectCommands{NativeMySQLFunction: true, Ref: ref, Steps: []ObjectStep{{SQL: source}}}
	analysis, err := AnalyzeObjectCommands(dialect.MySQL, cmds, opts)
	if err != nil || len(analysis.Statements) != 1 || analysis.Statements[0].Kind != "createfunction" ||
		analysis.Statements[0].ReturnsRows || !analysis.Statements[0].MayWrite || analysis.Statements[0].SQL != source {
		t.Fatalf("function creation boundary: %+v, %v", analysis.Statements, err)
	}
	cmds.Steps[0].SQL = source + "; " + source
	if _, err = AnalyzeObjectCommands(dialect.MySQL, cmds, opts); err == nil {
		t.Fatal("a batch of two top-level definitions must have separate plans")
	}
	for _, s := range []string{source, "ALTER FUNCTION `editorqa`.`核算值` COMMENT '修订'"} {
		req := ObjectPlanRequest{Action: "edit", Ref: ref, Definition: s}
		if _, err = mysqlPlanDDL(req, profile, opts, ObjectDetail{}, ObjectDefinition{}, false); !errors.Is(err, ErrCatalogUnsupported) {
			t.Fatalf("existing functions must remain read-only: %v", err)
		}
	}
}

func TestMySQLFunctionObjectPlanIntegration(t *testing.T) {
	dsn := os.Getenv("KOKO_CATALOG_MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("set KOKO_CATALOG_MYSQL_TEST_DSN to an isolated MySQL database")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var schema, account string
	var connection int
	if err = conn.QueryRowContext(ctx, "SELECT DATABASE(),CURRENT_USER(),CONNECTION_ID()").Scan(&schema, &account, &connection); err != nil || schema == "" {
		t.Fatalf("test requires a selected test database: %v", err)
	}
	name := fmt.Sprintf("chen_source_func_%d", time.Now().UnixNano())
	ref := ObjectRef{Database: schema, Schema: schema, Kind: FunctionKind}
	target := mysqlObjectIdent(schema) + "." + mysqlObjectIdent(name)
	const body = "BEGIN DECLARE total INT; IF n IS NULL THEN RETURN NULL; END IF; SET total=n+12; RETURN total; END"
	source := "CREATE FUNCTION " + target + "(n INT) RETURNS INT DETERMINISTIC NO SQL SQL SECURITY INVOKER COMMENT '合成积分' " + body
	build := func(req ObjectPlanRequest) ObjectCommands {
		t.Helper()
		cmd, err := BuildObjectCommands(ctx, conn, dialect.MySQL, req, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := AnalyzeObjectCommands(dialect.MySQL, cmd, AnalyzeOptions{MySQLVersion: 80400}); err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	createReq := ObjectPlanRequest{Action: "create", Ref: ref, Definition: source}
	create := build(createReq)
	if !create.NativeMySQLFunction || create.NativeMySQLProcedure || create.Ref.Name != name || create.Ref.Database != schema ||
		len(create.Steps) != 1 || create.Steps[0].SQL != source {
		t.Fatalf("source-first function plan: %+v", create)
	}
	var count int
	if err = conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA=? AND ROUTINE_NAME=? AND ROUTINE_TYPE='FUNCTION'", schema, name).Scan(&count); err != nil || count != 0 {
		t.Fatalf("preview must not create the function: %d, %v", count, err)
	}
	repeated := build(createReq)
	if repeated.Fingerprint != create.Fingerprint {
		t.Fatal("a repeated preview on the same connection should have identical evidence")
	}
	if _, err = conn.ExecContext(ctx, create.Steps[0].SQL); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := conn.ExecContext(context.Background(), "DROP FUNCTION "+target); err != nil {
			t.Errorf("fixture cleanup: %v", err)
		}
	}()
	if _, err = BuildObjectCommands(ctx, conn, dialect.MySQL, createReq, nil, nil); !errors.Is(err, ErrObjectAlreadyExists) {
		t.Fatalf("duplicate create plan: %v", err)
	}
	ref = create.Ref
	detail, err := MySQLObjectDetail(ctx, conn, dialect.MySQL, ref)
	if err != nil || len(detail.Parameters) != 1 || detail.Parameters[0].Name != "n" || detail.Parameters[0].Mode != "IN" ||
		detail.Properties["return_type"] != "int" || detail.Properties["is_deterministic"] != "YES" || detail.Properties["sql_data_access"] != "NO SQL" ||
		detail.Properties["security_type"] != "INVOKER" || detail.Properties["definer"] != account || detail.Properties["routine_comment"] != "合成积分" ||
		!slices.Contains(detail.Actions, "sourceEditor") || !slices.Contains(detail.Actions, "invoke") || slices.Contains(detail.Actions, "edit") {
		t.Fatalf("native attributes: %+v, %v", detail, err)
	}
	original, err := MySQLObjectDefinition(ctx, conn, dialect.MySQL, ref, nil)
	if err != nil || original.Status != "complete" || original.Source != "SHOW CREATE FUNCTION" || original.Version == "" || !strings.Contains(original.Text, body) {
		t.Fatalf("native definition: %s, %s, %v", original.Source, original.Status, err)
	}
	for _, f := range []string{"sql_mode", "character_set_client", "collation_connection", "database_collation"} {
		if _, ok := original.Environment[f]; !ok {
			t.Fatalf("missing creation environment field %s", f)
		}
	}
	seven := "7"
	req := ObjectPlanRequest{Action: "invoke", Ref: ref, Baseline: original.Version, Arguments: []ObjectArgument{{Mode: "value", Value: &seven}}}
	invoke := build(req)
	if !invoke.NativeMySQLFunction || len(invoke.Steps) != 1 {
		t.Fatal("expected one function invocation")
	}
	step := invoke.Steps[0]
	analysis, err := AnalyzeObjectCommands(dialect.MySQL, invoke, AnalyzeOptions{MySQLVersion: 80400})
	if err != nil || len(analysis.Statements) != 1 || !analysis.Statements[0].ReturnsRows || !analysis.Statements[0].MayWrite {
		t.Fatalf("a scalar stored function can write: %+v, %v", analysis.Statements, err)
	}
	if step.SQL != "SELECT "+target+"('7')" || step.BoundSQL != "SELECT "+target+"(?)" || step.ResultRole != "function_return" ||
		len(step.Args) != 1 || step.Args[0] != "7" {
		t.Fatalf("unexpected function call: %+v", step)
	}
	var scalar int
	if err = conn.QueryRowContext(ctx, step.BoundSQL, step.Args...).Scan(&scalar); err != nil || scalar != 19 {
		t.Fatalf("scalar function result: %d, %v", scalar, err)
	}
	req.Baseline = ""
	req.Arguments = []ObjectArgument{{Mode: "null"}}
	null := build(req)
	var nullable sql.NullInt64
	if err = conn.QueryRowContext(ctx, null.Steps[0].BoundSQL, null.Steps[0].Args...).Scan(&nullable); err != nil || nullable.Valid {
		t.Fatalf("SQL NULL return: %v, %v", nullable, err)
	}
	req.Baseline = strings.Repeat("0", 64)
	if _, err = BuildObjectCommands(ctx, conn, dialect.MySQL, req, nil, nil); !errors.Is(err, ErrObjectChanged) {
		t.Fatalf("stale function version: %v", err)
	}
	req = ObjectPlanRequest{Action: "edit", Ref: ref, Baseline: original.Version, Definition: source}
	if _, err = BuildObjectCommands(ctx, conn, dialect.MySQL, req, nil, nil); !errors.Is(err, ErrCatalogUnsupported) {
		t.Fatalf("native function body edits disabled: %v", err)
	}
	var after int
	if err = conn.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&after); err != nil || after != connection {
		t.Fatalf("function connection changed: %d, %v", after, err)
	}
	t.Logf("database=%s, account=%s, connection=%d; function input 7 returned 19, SQL NULL returned NULL; return type, creation environment and original read-only body verified", schema, account, connection)
}

func TestVerifiedMySQLCalculationBody(t *testing.T) {
	ref := ObjectRef{Database: "验收", Schema: "验收", Name: "计算", Kind: FunctionKind}
	for _, item := range []struct {
		body  string
		known bool
	}{
		{"RETURN 输入值+12", true},
		{"RETURN (输入值-2)*3", true},
		{"RETURN 19", true},
		{"RETURN other_routine(输入值)", false},
		{"RETURN (SELECT COUNT(*) FROM totals)", false},
		{"BEGIN INSERT INTO totals(n) VALUES(输入值); RETURN 输入值; END", false},
		{"RETURN @current_total", false},
	} {
		def := ObjectDefinition{Ref: ref, Status: "complete", Version: "native-version", Environment: map[string]string{"sql_mode": ""},
			Text: "CREATE DEFINER=`tester`@`localhost` FUNCTION `计算`(输入值 INT) RETURNS INT DETERMINISTIC NO SQL SQL SECURITY INVOKER COMMENT '常规测试' " + item.body}
		if got := mysqlCalculationDefinition(def); got != item.known {
			t.Errorf("body %q: got %v want %v", item.body, got, item.known)
		}
		def.Status = "restricted"
		if mysqlCalculationDefinition(def) {
			t.Fatal("restricted routine classified")
		}
		def.Status = "complete"
		def.Version = ""
		if mysqlCalculationDefinition(def) {
			t.Fatal("unversioned routine classified")
		}
	}
}

// The second connection observes durable data only. The fixture table has
// exactly one dedicated counter row; this test restores its original value.
func TestMySQLCalculationSavepointAndDDLBoundary(t *testing.T) {
	dsn := os.Getenv("KOKO_MYSQL_CALCULATION_TEST_DSN")
	if dsn == "" {
		t.Skip("set KOKO_MYSQL_CALCULATION_TEST_DSN to an isolated native 8.4 fixture with 事务边界校验")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal("invalid isolated MySQL DSN")
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	connect := func() *sql.Conn {
		t.Helper()
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	owner, observer := connect(), connect()
	defer owner.Close()
	defer observer.Close()
	exec := func(c *sql.Conn, q string, args ...any) {
		t.Helper()
		if _, err := c.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	num := func(c *sql.Conn, q string, args ...any) int {
		t.Helper()
		var n int
		if err := c.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var schema, version string
	if err = owner.QueryRowContext(ctx, "SELECT DATABASE(),VERSION()").Scan(&schema, &version); err != nil {
		t.Fatal(err)
	}
	profile, err := ReadMySQLObjectProfile(ctx, owner, dialect.MySQL)
	if err != nil || !profile.native84() {
		t.Fatalf("requires native MySQL 8.4: %v", err)
	}
	a, b := num(owner, "SELECT CONNECTION_ID()"), num(observer, "SELECT CONNECTION_ID()")
	if a == b {
		t.Fatal("observation requires separate connections")
	}
	ref := ObjectRef{Database: schema, Schema: schema, Kind: FunctionKind, Name: fmt.Sprintf("chen_b_calc_%d", time.Now().UnixNano())}
	target := mysqlQualified(ref)
	exec(owner, "CREATE FUNCTION "+target+"(输入值 INT) RETURNS INT DETERMINISTIC NO SQL RETURN 输入值+12")
	defer func() {
		if _, err := owner.ExecContext(context.Background(), "DROP FUNCTION IF EXISTS "+target); err != nil {
			t.Error(err)
		}
	}()
	const read = "SELECT 积分 FROM 事务边界校验 WHERE 编号=1"
	const write = "UPDATE 事务边界校验 SET 积分=? WHERE 编号=1"
	original := num(observer, read)
	defer func() {
		if _, err := observer.ExecContext(context.Background(), write, original); err != nil {
			t.Error(err)
		}
	}()
	def, err := MySQLObjectDefinition(ctx, owner, dialect.MySQL, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	seven := "7"
	req := ObjectPlanRequest{Action: "invoke", Ref: ref, Baseline: def.Version, Arguments: []ObjectArgument{{Mode: "value", Value: &seven}}}
	plan, err := BuildObjectCommands(ctx, owner, dialect.MySQL, req, nil, nil)
	if err != nil || !plan.VerifiedCalculation || len(plan.Steps) != 1 {
		t.Fatalf("expected versioned native calculation: %v", err)
	}
	req.Baseline = ""
	noVersion, err := BuildObjectCommands(ctx, owner, dialect.MySQL, req, nil, nil)
	if err != nil || noVersion.VerifiedCalculation {
		t.Fatalf("unversioned invocation must remain unknown: %v", err)
	}

	exec(owner, "START TRANSACTION")
	defer func() {
		if _, err := owner.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			t.Error(err)
		}
	}()
	exec(owner, "SAVEPOINT chen_b_before_calc")
	step := plan.Steps[0]
	if got := num(owner, step.BoundSQL, step.Args...); got != 19 {
		t.Fatalf("wanted 19, got %d", got)
	}
	exec(owner, "ROLLBACK TO SAVEPOINT chen_b_before_calc")
	exec(owner, write, original+1)
	drop, err := BuildObjectCommands(ctx, owner, dialect.MySQL, ObjectPlanRequest{Action: "drop", Ref: ref}, nil, nil)
	if err != nil || len(drop.Steps) != 1 || drop.Steps[0].SQL != "DROP FUNCTION "+target {
		t.Fatalf("drop plan: %v", err)
	}
	if num(owner, read) != original+1 || num(observer, read) != original {
		t.Fatal("an unapplied preview changed transaction visibility")
	}
	exec(owner, "ROLLBACK TO SAVEPOINT chen_b_before_calc")
	if num(owner, read) != original {
		t.Fatal("preview ended or changed the transaction")
	}
	exec(owner, write, original+2)
	exec(owner, drop.Steps[0].SQL)
	if num(observer, read) != original+2 || num(owner, "SELECT CONNECTION_ID()") != a {
		t.Fatal("native DROP did not expose the prior write on the original connection")
	}
	t.Logf("native=%s connection=%d independent=%d; calculation 7->19; savepoint survived; unsubmitted DROP kept independent value %d; explicit native DROP made %d visible", version, a, b, original, original+2)
}
