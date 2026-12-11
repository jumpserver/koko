package sqlservice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/chen/dialect"
)

func TestMySQLProcedureSourceEditor(t *testing.T) {
	opts := AnalyzeOptions{MySQLVersion: 80400}
	ref := ObjectRef{Database: "editorqa", Schema: "editorqa", Kind: ProcedureKind}
	source := "CREATE PROCEDURE `editorqa`.`总计`(IN a INT, INOUT b INT, OUT c INT) BEGIN SET b=b+a; SET c=b*2; SELECT b; SELECT c; END"
	h, err := mysqlObjectHeader(source, ref, opts)
	if err != nil || h.name != "总计" {
		t.Fatalf("procedure identity: %q %v", h.name, err)
	}
	ref.Name = h.name
	native := MySQLObjectProfile{Product: dialect.MySQL, nativeMySQL: true, fields: map[string]bool{"ROUTINES.ROUTINE_SCHEMA": true, "ROUTINES.ROUTINE_NAME": true, "ROUTINES.ROUTINE_TYPE": true}}
	caps := CatalogCapabilities{Collections: map[string]CatalogCollection{}}
	native.addCollections(&caps)
	if !slices.Contains(caps.Collections["routine"].Actions, "procedureSourceEditor") || !slices.Contains(native.Actions(ProcedureKind), "sourceEditor") {
		t.Fatal("wrong editor scope", caps, native.Actions(FunctionKind))
	}
	for _, distribution := range []struct {
		banner, comment string
		native          bool
	}{
		{"8.4.8", "MySQL Community Server - GPL", true}, {"9.6.0", "Homebrew", true}, {"11.4.2-MariaDB", "Homebrew", false}, {"8.0.36", "Percona Server", false},
	} {
		if nativeMySQLDistribution(distribution.banner, distribution.comment) != distribution.native {
			t.Fatalf("unexpected product detection for %s / %s", distribution.banner, distribution.comment)
		}
	}
	req := ObjectPlanRequest{Action: "create", Ref: ref, Definition: source}
	steps, err := mysqlPlanDDL(req, native, opts, ObjectDetail{}, ObjectDefinition{}, false)
	if err != nil || len(steps) != 1 || steps[0].SQL != source {
		t.Fatalf("unexpected CREATE steps: %v %v", steps, err)
	}
	analysis, err := AnalyzeObjectCommands(dialect.MySQL, ObjectCommands{Steps: steps, NativeMySQLProcedure: true}, opts)
	if err != nil || len(analysis.Statements) != 1 || analysis.Statements[0].Kind != "createprocedure" || analysis.Statements[0].ReturnsRows || !analysis.Statements[0].MayWrite || analysis.Statements[0].SQL != source {
		t.Fatalf("compound CREATE classification: %v %v", analysis, err)
	}
	script := ObjectCommands{Steps: []ObjectStep{{SQL: source + "; " + source}}, NativeMySQLProcedure: true}
	if _, err := AnalyzeObjectCommands(dialect.MySQL, script, opts); err == nil {
		t.Fatal("the editor accepts only one definition per step")
	}
	req.Action = "edit"
	if _, err = mysqlPlanDDL(req, native, opts, ObjectDetail{}, ObjectDefinition{}, false); err == nil {
		t.Fatal("stored body cannot be replaced in this editor")
	}
	req.Definition = "ALTER PROCEDURE `editorqa`.`总计` COMMENT '合计;结果';"
	steps, err = mysqlPlanDDL(req, native, opts, ObjectDetail{}, ObjectDefinition{}, false)
	if err != nil || len(steps) != 1 || steps[0].SQL != req.Definition {
		t.Fatalf("unexpected COMMENT steps: %v %v", steps, err)
	}
	analysis, err = AnalyzeObjectCommands(dialect.MySQL, ObjectCommands{Steps: steps, NativeMySQLProcedure: true}, opts)
	if err != nil || len(analysis.Statements) != 1 || analysis.Statements[0].Kind != "alterprocedure" {
		t.Fatalf("comment classification: %v %v", analysis, err)
	}
}

// The caller supplies an isolated MySQL test schema with routine creation privileges.
func TestMySQLProcedureObjectPlanIntegration(t *testing.T) {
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
	var schema string
	var pid, auto int
	if err = conn.QueryRowContext(ctx, "SELECT DATABASE(),CONNECTION_ID(),@@autocommit").Scan(&schema, &pid, &auto); err != nil || schema == "" || auto != 1 {
		t.Fatalf("test requires an automatic connection to a dedicated database: %v", err)
	}
	name := fmt.Sprintf("chen_source_proc_%d", time.Now().UnixNano())
	ref := ObjectRef{Database: schema, Schema: schema, Kind: ProcedureKind}
	qualified := mysqlObjectIdent(schema) + "." + mysqlObjectIdent(name)
	source := "CREATE PROCEDURE " + qualified + "(IN a INT, INOUT b INT, OUT c INT) BEGIN SET b=b+a; SET c=b*2; SELECT b AS first_total; SELECT c AS second_total; END"
	build := func(req ObjectPlanRequest) ObjectCommands {
		t.Helper()
		cmd, err := BuildObjectCommands(ctx, conn, dialect.MySQL, req, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = AnalyzeObjectCommands(dialect.MySQL, cmd, AnalyzeOptions{MySQLVersion: 80400}); err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	createReq := ObjectPlanRequest{Action: "create", Ref: ref, Definition: source}
	create := build(createReq)
	if !create.NativeMySQLProcedure || create.Ref.Name != name || create.Ref.Schema != schema || len(create.Steps) != 1 || create.Steps[0].SQL != source {
		t.Fatal("wrong object binding or creation SQL")
	}
	var count int
	if err = conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA=? AND ROUTINE_NAME=?", schema, name).Scan(&count); err != nil || count != 0 {
		t.Fatalf("preview created a routine: %d %v", count, err)
	}
	create = build(createReq)
	if _, err = conn.ExecContext(ctx, create.Steps[0].SQL); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := conn.ExecContext(context.Background(), "DROP PROCEDURE "+qualified); err != nil {
			t.Errorf("test fixture cleanup: %v", err)
		}
	}()
	ref = create.Ref
	detail, err := MySQLObjectDetail(ctx, conn, dialect.MySQL, ref)
	if err != nil || !slices.Contains(detail.Actions, "sourceEditor") || len(detail.Parameters) != 3 {
		t.Fatalf("procedure parameters: %v, %v", detail.Parameters, err)
	}
	readBody := func() string {
		t.Helper()
		var body string
		if err := conn.QueryRowContext(ctx, "SELECT ROUTINE_DEFINITION FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA=? AND ROUTINE_NAME=? AND ROUTINE_TYPE='PROCEDURE'", schema, name).Scan(&body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	originalBody := readBody()
	original, err := MySQLObjectDefinition(ctx, conn, dialect.MySQL, ref, nil)
	if err != nil || original.Status != "complete" || !strings.Contains(original.Text, "second_total") {
		t.Fatalf("native definition status %q: %v", original.Status, err)
	}
	one, three := "1", "3"
	req := ObjectPlanRequest{Action: "invoke", Ref: ref, Baseline: original.Version, BindingID: "integration_123456", Arguments: []ObjectArgument{{Mode: "value", Value: &one}, {Mode: "value", Value: &three}}}
	invoke := build(req)
	if len(invoke.Steps) != 4 || invoke.Steps[1].ResultRole != "business_result" || invoke.Steps[2].ResultRole != "output_parameters" || !invoke.Steps[3].Cleanup {
		t.Fatal("unexpected IN/INOUT/OUT plan")
	}
	var values []int
	for _, step := range invoke.Steps {
		statement := step.BoundSQL
		if statement == "" {
			statement = step.SQL
		}
		rows, err := conn.QueryContext(ctx, statement, step.Args...)
		if err != nil {
			t.Fatal(err)
		}
		for {
			cols, err := rows.Columns()
			if err != nil {
				rows.Close()
				t.Fatal(err)
			}
			for rows.Next() {
				val := make([]int, len(cols))
				dest := make([]any, len(cols))
				for i := range val {
					dest[i] = &val[i]
				}
				if err = rows.Scan(dest...); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				values = append(values, val...)
			}
			if !rows.NextResultSet() {
				break
			}
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if err = rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(values, []int{4, 8, 4, 8}) {
		t.Fatalf("business and output values: %v", values)
	}
	comment := "核算'四\\轮"
	edit := build(ObjectPlanRequest{Action: "edit", Ref: ref, Baseline: original.Version, Comment: &comment})
	if len(edit.Steps) != 1 || edit.Recovery != nil {
		t.Fatal("comment change must be a single native ALTER")
	}
	if _, err = conn.ExecContext(ctx, edit.Steps[0].SQL); err != nil {
		t.Fatal(err)
	}
	after, err := MySQLObjectDetail(ctx, conn, dialect.MySQL, ref)
	if err != nil || !reflect.DeepEqual(after.Parameters, detail.Parameters) || after.Properties["routine_comment"] != comment || after.Properties["definer"] != detail.Properties["definer"] || after.Properties["security_type"] != detail.Properties["security_type"] || readBody() != originalBody {
		t.Fatalf("changed native routine metadata: %v", err)
	}
	updated, err := MySQLObjectDefinition(ctx, conn, dialect.MySQL, ref, nil)
	if err != nil || updated.Version == original.Version || !strings.Contains(updated.Text, "BEGIN SET b=b+a; SET c=b*2; SELECT b AS first_total; SELECT c AS second_total; END") {
		t.Fatalf("comment change did not retain the stored definition: %v", err)
	}
	if _, err = BuildObjectCommands(ctx, conn, dialect.MySQL, req, nil, nil); !errors.Is(err, ErrObjectChanged) {
		t.Fatalf("stale definition version: %v", err)
	}
	empty := ""
	clear := ObjectPlanRequest{Action: "edit", Ref: ref, Baseline: updated.Version, Comment: &empty}
	if _, err = BuildObjectCommands(ctx, conn, dialect.MySQL, clear, nil, nil); !errors.Is(err, ErrMySQLProcedureCommentClearUnsupported) {
		t.Fatalf("clear preview: %v", err)
	}
	retained, err := MySQLObjectDetail(ctx, conn, dialect.MySQL, ref)
	if err != nil || retained.Properties["routine_comment"] != comment || readBody() != originalBody {
		t.Fatalf("unsupported clear changed the routine: %v", err)
	}
	t.Logf("database=%s, connection=%d, business and output values=%v; original body, parameters, security and definer retained", schema, pid, values)
	var afterPID int
	if err = conn.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&afterPID); err != nil || afterPID != pid {
		t.Errorf("connection changed: %v", err)
	}
}
