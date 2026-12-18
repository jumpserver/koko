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

func TestMySQLRoutineCommentGrant(t *testing.T) {
	ref := ObjectRef{Database: "app", Schema: "app", Name: "积分", Kind: FunctionKind}
	for _, tc := range []struct {
		grant            string
		partial, allowed bool
	}{
		{"GRANT EXECUTE, ALTER ROUTINE ON FUNCTION `app`.`积分` TO `user`@`%`", false, true},
		{"GRANT EXECUTE, ALTER ROUTINE ON PROCEDURE `app`.`积分` TO `user`@`%`", false, false},
		{"GRANT EXECUTE ON FUNCTION `app`.`积分` TO `user`@`%`", false, false},
		{"GRANT ALTER ROUTINE ON `app`.* TO `user`@`%`", true, true},
		{"GRANT ALL PRIVILEGES ON *.* TO `user`@`%`", true, false},
		{"GRANT ALTER ROUTINE ON *.* TO `user`@`%`", false, true},
	} {
		if mysqlRoutineAlterGrant(tc.grant, ref, tc.partial) != tc.allowed {
			t.Errorf("grant %q, partial=%t", tc.grant, tc.partial)
		}
	}
}

func TestMySQLRoutineCommentEvidence(t *testing.T) {
	env := mysqlPlanContext{Charset: "utf8mb4", ResultCharset: "utf8mb4", Collation: "utf8mb4_bin"}
	comment := "新'注释"
	req := ObjectPlanRequest{Action: "edit", Ref: ObjectRef{Database: "app", Schema: "app", Kind: FunctionKind, Name: "f"}, Comment: &comment}
	old := ObjectDefinition{Status: "complete", Version: "v1", Text: "CREATE FUNCTION f() RETURNS INT RETURN 1", Environment: map[string]string{"sql_mode": "", "character_set_client": "latin1", "collation_connection": "latin1_bin", "database_collation": "utf8mb4_bin"}}
	detail := ObjectDetail{Properties: map[string]any{"definer": "u@h", "security_type": "INVOKER", "sql_data_access": "NO SQL", "is_deterministic": "YES", "routine_type": "FUNCTION", "routine_comment": "", "parameters_available": true, "return_type": "int"}}
	for k, v := range old.Environment {
		detail.Properties[k] = v
	}
	check := func(want error) {
		t.Helper()
		err := checkMySQLRoutineComment(env, req, old, detail, AnalyzeOptions{})
		if !errors.Is(err, want) {
			t.Errorf("got %v, want %v", err, want)
		}
	}
	check(nil)
	delete(old.Environment, "sql_mode")
	check(ErrCatalogForbidden)
	old.Environment["sql_mode"] = ""
	comment = "积分🎯"
	check(ErrMySQLRoutineCommentEncoding)
	comment = strings.Repeat("字", 21846)
	check(ErrMySQLRoutineCommentTooLong)
	comment = strings.Repeat("字", 21845)
	check(nil)
	env.Charset = "latin1"
	comment = "新"
	check(ErrMySQLRoutineCommentEncoding)
	comment = "new"
	check(nil)
}

func TestMySQLRoutineCommentObjectPlanIntegration(t *testing.T) {
	dsn := os.Getenv("KOKO_CATALOG_MYSQL_COMMENT_TEST_DSN")
	if dsn == "" {
		t.Skip("set KOKO_CATALOG_MYSQL_COMMENT_TEST_DSN to the isolated native MySQL 8.4 database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var schema, mode string
	if err = c.QueryRowContext(ctx, "SELECT DATABASE(),@@session.sql_mode").Scan(&schema, &mode); err != nil {
		t.Fatal(err)
	}
	p, err := ReadMySQLObjectProfile(ctx, c, dialect.MySQL)
	if err != nil || !p.native84() {
		t.Fatalf("requires native 8.4: %v", err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := c.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	setMode := func(value string) {
		t.Helper()
		if _, err := c.ExecContext(ctx, "SET SESSION sql_mode=?", value); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []ObjectKind{FunctionKind, ProcedureKind} {
		t.Run(string(kind), func(t *testing.T) {
			name := fmt.Sprintf("chen_note_%s_%d", kind, time.Now().UnixNano())
			ref := ObjectRef{Database: schema, Schema: schema, Kind: kind, Name: name}
			target := mysqlQualified(ref)
			typ := strings.ToUpper(string(kind))
			setMode("PIPES_AS_CONCAT,ANSI_QUOTES")
			body := "(n INT) RETURNS INT DETERMINISTIC NO SQL SQL SECURITY INVOKER COMMENT '初始' RETURN n+2"
			if kind == ProcedureKind {
				body = "(IN n INT) READS SQL DATA SQL SECURITY INVOKER COMMENT '初始' SELECT n+2"
			}
			exec("CREATE " + typ + " " + target + body)
			defer exec("DROP " + typ + " " + target)
			setMode(mode)
			read := func() (ObjectDetail, ObjectDefinition) {
				t.Helper()
				d, err := MySQLObjectDetail(ctx, c, dialect.MySQL, ref)
				if err != nil {
					t.Fatal(err)
				}
				s, err := MySQLObjectDefinition(ctx, c, dialect.MySQL, ref, nil)
				if err != nil || s.Status != "complete" {
					t.Fatalf("definition: %v, %s", err, s.Status)
				}
				return d, s
			}
			before, old := read()
			if !slices.Contains(before.Actions, "editComment") || !slices.Contains(before.Actions, "drop") {
				t.Fatal(before.Actions)
			}
			comment := "审定'甲" + string(rune(92)) + "路径"
			req := ObjectPlanRequest{Action: "edit", Ref: ref, Baseline: old.Version, Comment: &comment}
			plan := func() ObjectCommands {
				t.Helper()
				cmd, err := BuildObjectCommands(ctx, c, dialect.MySQL, req, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				return cmd
			}
			first := plan()
			setMode("ANSI_QUOTES,NO_BACKSLASH_ESCAPES")
			changed := plan()
			if first.Fingerprint == changed.Fingerprint {
				t.Fatal("changed session SQL mode did not invalidate preview")
			}
			if len(changed.Steps) != 1 || changed.Recovery != nil || !strings.HasPrefix(changed.Steps[0].SQL, "ALTER "+typ+" "+target+" COMMENT ") {
				t.Fatal("expected a single in-place COMMENT")
			}
			if _, err := AnalyzeObjectCommands(dialect.MySQL, changed, AnalyzeOptions{MySQLSQLMode: "ANSI_QUOTES,NO_BACKSLASH_ESCAPES", MySQLVersion: 80411}); err != nil {
				t.Fatal(err)
			}
			_, still := read()
			if still.Version != old.Version {
				t.Fatal("preview changed the routine")
			}
			exec(changed.Steps[0].SQL)
			after, updated := read()
			if after.Properties["routine_comment"] != comment || updated.Version == old.Version || !reflect.DeepEqual(before.Parameters, after.Parameters) || !reflect.DeepEqual(old.Environment, updated.Environment) {
				t.Fatal("comment, signature or creation environment mismatch")
			}
			for k, v := range before.Properties {
				if k != "last_altered" && k != "routine_comment" && !reflect.DeepEqual(v, after.Properties[k]) {
					t.Errorf("changed attribute %s", k)
				}
			}
			var result int
			invocation := "SELECT " + target + "(5)"
			if kind == ProcedureKind {
				invocation = "CALL " + target + "(5)"
			}
			if err := c.QueryRowContext(ctx, invocation).Scan(&result); err != nil || result != 7 {
				t.Fatalf("invocation: %d, %v", result, err)
			}
			if _, err := BuildObjectCommands(ctx, c, dialect.MySQL, req, nil, nil); !errors.Is(err, ErrObjectChanged) {
				t.Fatalf("stale definition: %v", err)
			}
			req.Baseline = updated.Version
			comment = ""
			clearErr := ErrMySQLProcedureCommentClearUnsupported
			if kind == FunctionKind {
				clearErr = ErrMySQLFunctionCommentClearUnsupported
			}
			if _, err := BuildObjectCommands(ctx, c, dialect.MySQL, req, nil, nil); !errors.Is(err, clearErr) {
				t.Fatalf("unsupported clear: %v", err)
			}
			comment = "🎯"
			if _, err := BuildObjectCommands(ctx, c, dialect.MySQL, req, nil, nil); !errors.Is(err, ErrMySQLRoutineCommentEncoding) {
				t.Fatalf("lossy input: %v", err)
			}
			_, retained := read()
			if retained.Version != updated.Version {
				t.Fatal("refused edits changed the definition")
			}
		})
	}
}
