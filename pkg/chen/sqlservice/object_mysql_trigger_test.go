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

func TestMySQLTriggerSourceEditor(t *testing.T) {
	profile := MySQLObjectProfile{Product: dialect.MySQL, nativeMySQL: true, Version: dialect.Version{Major: 8, Minor: 4}}
	scope := ObjectRef{Kind: TriggerKind, Database: "测试库", Schema: "测试库", Table: "积分表"}
	const source = "CREATE TRIGGER `测试库`.`核算` BEFORE INSERT ON `测试库`.`积分表` FOR EACH ROW BEGIN SET NEW.积分=NEW.积分+1; SET NEW.备注='已核算'; END"
	opts := AnalyzeOptions{MySQLVersion: 80400}
	header, err := mysqlObjectHeader(source, scope, opts)
	if err != nil || header.name != "核算" {
		t.Fatalf("source identity: name=%q, err=%v", header.name, err)
	}
	scope.Name = header.name
	req := ObjectPlanRequest{Action: "create", Ref: scope, Definition: source}
	steps, err := mysqlPlanDDL(req, profile, opts, ObjectDetail{}, ObjectDefinition{}, false)
	if err != nil || len(steps) != 1 || steps[0].SQL != source {
		t.Fatalf("expected one unchanged CREATE statement: steps=%v, err=%v", steps, err)
	}
	analysis, err := AnalyzeObjectCommands(dialect.MySQL, ObjectCommands{Ref: scope, Steps: steps}, opts)
	if err != nil || len(analysis.Statements) != 1 || analysis.Statements[0].Kind != "createtrigger" ||
		analysis.Statements[0].ReturnsRows || !analysis.Statements[0].MayWrite {
		t.Fatalf("compound CREATE classification: %+v, err=%v", analysis.Statements, err)
	}
	for _, source := range []string{
		strings.Replace(source, "`测试库`.`积分表`", "`测试库`.`另一表`", 1),
		strings.Replace(source, "`测试库`.`积分表`", "`积分表`", 1),
	} {
		req.Definition = source
		if _, err := mysqlPlanDDL(req, profile, opts, ObjectDetail{}, ObjectDefinition{}, false); err == nil {
			t.Fatalf("accepted a definition without its selected, schema-qualified parent: %s", source)
		}
	}
	req.Action, req.Definition = "edit", source
	if _, err := mysqlPlanDDL(req, profile, opts, ObjectDetail{}, ObjectDefinition{}, false); !errors.Is(err, ErrCatalogUnsupported) {
		t.Fatalf("editing the existing native trigger body: %v", err)
	}
}

// Both isolated schemas must have the two tables below, with integer 积分 and text 备注 columns.
func TestMySQLTriggerObjectPlanIntegration(t *testing.T) {
	dsn := os.Getenv("KOKO_CATALOG_MYSQL_TRIGGER_TEST_DSN")
	if dsn == "" {
		t.Skip("set KOKO_CATALOG_MYSQL_TRIGGER_TEST_DSN and KOKO_CATALOG_MYSQL_TRIGGER_PEER_SCHEMA to isolated MySQL 8.4 fixtures")
	}
	peer := os.Getenv("KOKO_CATALOG_MYSQL_TRIGGER_PEER_SCHEMA")
	if peer == "" {
		t.Fatal("set KOKO_CATALOG_MYSQL_TRIGGER_PEER_SCHEMA to a second isolated schema")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal("invalid MySQL trigger test DSN")
	}
	t.Cleanup(func() { db.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	connect := func() *sql.Conn {
		t.Helper()
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	first, second := connect(), connect()
	var primary string
	if err := first.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&primary); err != nil || primary == "" || primary == peer {
		t.Fatalf("test requires two distinct isolated schemas: database=%q peer=%q, err=%v", primary, peer, err)
	}
	if _, err := second.ExecContext(ctx, "USE "+mysqlObjectIdent(peer)); err != nil {
		t.Fatal(err)
	}

	const tableA, tableB = "原生联验明细", "原生联验汇总"
	name := fmt.Sprintf("对象单测_%d", time.Now().UnixNano())
	create := func(schema, table string) ObjectPlanRequest {
		ref := ObjectRef{Kind: TriggerKind, Database: schema, Schema: schema, Table: table}
		definition := fmt.Sprintf("CREATE TRIGGER %s.%s BEFORE INSERT ON %s.%s FOR EACH ROW BEGIN SET NEW.积分=NEW.积分+1; SET NEW.备注='单测'; END",
			mysqlObjectIdent(schema), mysqlObjectIdent(name), mysqlObjectIdent(schema), mysqlObjectIdent(table))
		return ObjectPlanRequest{Action: "create", Ref: ref, Definition: definition}
	}
	build := func(conn *sql.Conn, req ObjectPlanRequest) ObjectCommands {
		t.Helper()
		plan, err := BuildObjectCommands(ctx, conn, dialect.MySQL, req, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	dropped := make(map[string]bool)
	applyCreate := func(conn *sql.Conn, req ObjectPlanRequest) (ObjectRef, ObjectDefinition) {
		t.Helper()
		plan := build(conn, req)
		ref := plan.Ref
		if ref.Name != name || ref.Table != req.Ref.Table || ref.Schema != req.Ref.Schema || len(plan.Steps) != 1 || plan.Steps[0].SQL != req.Definition {
			t.Fatalf("unexpected resolved reference or CREATE preview: %+v", plan)
		}
		if _, err := conn.ExecContext(ctx, plan.Steps[0].SQL); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if !dropped[ref.Schema] {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if _, err := conn.ExecContext(cleanup, "DROP TRIGGER "+mysqlQualified(ref)); err != nil {
					t.Errorf("clean up %s: %v", mysqlQualified(ref), err)
				}
			}
		})
		detail, err := MySQLObjectDetail(ctx, conn, dialect.MySQL, ref)
		if err != nil || len(detail.Related) != 1 || detail.Related[0].Ref.Name != ref.Table ||
			!slices.Contains(detail.Actions, "sourceEditor") || slices.Contains(detail.Actions, "edit") || slices.Contains(detail.Actions, "invoke") {
			t.Fatalf("trigger parent or actions: %+v, err=%v", detail, err)
		}
		def, err := MySQLObjectDefinition(ctx, conn, dialect.MySQL, ref, nil)
		if err != nil || def.Source != "SHOW CREATE TRIGGER" || def.Status != "complete" || def.Version == "" || !strings.Contains(def.Text, "单测") {
			t.Fatalf("definition readback: source=%s, status=%s, err=%v", def.Source, def.Status, err)
		}
		return ref, def
	}
	a, defA := applyCreate(first, create(primary, tableA))
	conflict, err := BuildObjectCommands(ctx, first, dialect.MySQL, create(primary, tableB), nil, nil)
	if !errors.Is(err, ErrObjectAlreadyExists) || conflict.Ref.Name != name || conflict.Ref.Schema != primary || conflict.Ref.Table != tableA {
		t.Fatalf("expected the existing parent %s.%s: got %+v, err=%v", primary, tableA, conflict.Ref, err)
	}
	b, defB := applyCreate(second, create(peer, tableB))
	req := ObjectPlanRequest{Action: "drop", Ref: a, Baseline: defA.Version}
	wrong := req
	wrong.Ref.Table = tableB
	if _, err := BuildObjectCommands(ctx, first, dialect.MySQL, wrong, nil, nil); !errors.Is(err, ErrCatalogNotFound) {
		t.Fatalf("drop request for the wrong parent: %v", err)
	}
	stale := req
	stale.Baseline = "stale-definition"
	if _, err := BuildObjectCommands(ctx, first, dialect.MySQL, stale, nil, nil); !errors.Is(err, ErrObjectChanged) {
		t.Fatalf("drop request with stale definition: %v", err)
	}
	drop := build(first, req)
	if len(drop.Steps) != 1 || drop.Steps[0].SQL != "DROP TRIGGER "+mysqlQualified(a) {
		t.Fatalf("drop preview targeted the wrong trigger: %+v", drop.Steps)
	}
	if _, err := first.ExecContext(ctx, drop.Steps[0].SQL); err != nil {
		t.Fatal(err)
	}
	dropped[primary] = true
	if _, err := MySQLObjectDetail(ctx, first, dialect.MySQL, a); !errors.Is(err, ErrCatalogNotFound) {
		t.Fatalf("dropped trigger metadata: %v", err)
	}
	survivor, err := MySQLObjectDefinition(ctx, second, dialect.MySQL, b, nil)
	if err != nil || survivor.Text != defB.Text || survivor.Version != defB.Version {
		t.Fatalf("peer trigger changed after dropping %s: %v", mysqlQualified(a), err)
	}
}
