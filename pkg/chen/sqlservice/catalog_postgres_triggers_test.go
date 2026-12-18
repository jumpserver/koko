package sqlservice

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/jumpserver/koko/pkg/chen/dialect"
)

// The caller owns the schema and rolls back the entire fixture.
func checkPostgresTriggerEditor(t *testing.T, ctx context.Context, conn *sql.Conn, database, schema string) {
	exec := func(stmt string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, strings.ReplaceAll(stmt, "$ns", schema)); err != nil {
			t.Fatal(err)
		}
	}
	build := func(req ObjectPlanRequest) ObjectCommands {
		t.Helper()
		result, err := BuildObjectCommands(ctx, conn, dialect.PostgreSQL, req, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	exec(`CREATE TABLE $ns.trigger_parent(n integer);
CREATE TABLE $ns.trigger_events(level text);
CREATE TABLE $ns.trigger_part(n integer) PARTITION BY RANGE(n);
CREATE TABLE $ns.trigger_leaf PARTITION OF $ns.trigger_part DEFAULT;
CREATE FUNCTION $ns.trigger_recorder() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN INSERT INTO $ns.trigger_events VALUES (TG_LEVEL); RETURN NULL; END$$`)
	relations, err := RelationRows(ctx, conn, dialect.PostgreSQL, CatalogRelationRequest{Database: database, Schema: schema, Query: "trigger_"})
	if err != nil {
		t.Fatal(err)
	}
	if len(relations) != 4 {
		t.Fatalf("expected four parent-table candidates, got %v", relations)
	}
	for _, rel := range relations {
		if rel.CanCreateTrigger != (rel.Name == "trigger_parent" || rel.Name == "trigger_events") {
			t.Fatalf("wrong trigger creation eligibility for %s", rel.Name)
		}
	}
	ref := ObjectRef{Kind: TriggerKind, Database: database, Schema: schema, Table: "trigger_parent"}
	source := "CREATE TRIGGER recorder AFTER INSERT ON " + schema + ".trigger_parent FOR EACH ROW EXECUTE FUNCTION " + schema + ".trigger_recorder()"
	plan := build(ObjectPlanRequest{Action: "create", Ref: ref, Definition: source})
	ref.Name = "recorder"
	if plan.Ref.Name != ref.Name || plan.Ref.Table != ref.Table || len(plan.Steps) != 1 || plan.Steps[0].SQL != source {
		t.Fatalf("wrong trigger preview: %+v", plan)
	}
	exec(plan.Steps[0].SQL)
	exec(`INSERT INTO $ns.trigger_parent VALUES(1),(2);
COMMENT ON TRIGGER recorder ON $ns.trigger_parent IS 'trigger editor test';
ALTER TABLE $ns.trigger_parent DISABLE TRIGGER recorder`)
	detail, err := PostgreSQLObjectDetail(ctx, conn, ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(detail.Actions, "sourceEditor") || len(detail.Related) != 2 {
		t.Fatalf("wrong trigger actions or related objects: %+v", detail)
	}
	original, err := PostgreSQLObjectDefinition(ctx, conn, ref, detail.OID, nil)
	if err != nil || original.Status != "complete" || original.Version == "" {
		t.Fatalf("trigger definition: %+v %v", original, err)
	}
	edited := strings.Replace(original.Text, "FOR EACH ROW", "FOR EACH STATEMENT", 1)
	plan = build(ObjectPlanRequest{Action: "edit", Ref: ref, OID: detail.OID, Baseline: original.Version, Definition: edited})
	if len(plan.Steps) != 3 || !plan.Steps[0].VerifyAfter || !strings.Contains(plan.Steps[1].SQL, "CREATE OR REPLACE TRIGGER") || !strings.Contains(plan.Steps[2].SQL, "DISABLE TRIGGER") {
		t.Fatalf("expected locked native replacement preserving disabled state, got %+v", plan.Steps)
	}
	for _, step := range plan.Steps {
		exec(step.SQL)
	}
	updated, err := PostgreSQLObjectDetail(ctx, conn, ref, detail.OID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.OID != detail.OID || updated.Properties["state"] != "D" || updated.Properties["orientation"] != "STATEMENT" || updated.Properties["comment"] != "trigger editor test" || len(updated.Related) != 2 || updated.Related[1].OID != detail.Related[1].OID {
		t.Fatalf("native replacement lost trigger metadata: %+v", updated)
	}
	definition, err := PostgreSQLObjectDefinition(ctx, conn, ref, detail.OID, nil)
	if err != nil || original.Version == definition.Version || !strings.Contains(definition.Text, "FOR EACH STATEMENT") {
		t.Fatalf("expected fresh native definition: %+v %v", definition, err)
	}
	exec(`ALTER TABLE $ns.trigger_parent ENABLE TRIGGER recorder;
INSERT INTO $ns.trigger_parent VALUES(3),(4)`)
	var rowCalls, statementCalls int
	err = conn.QueryRowContext(ctx, "SELECT count(*) FILTER(WHERE level='ROW'),count(*) FILTER(WHERE level='STATEMENT') FROM "+schema+".trigger_events").Scan(&rowCalls, &statementCalls)
	if err != nil || rowCalls != 2 || statementCalls != 1 {
		t.Fatalf("trigger calls: row=%d statement=%d err=%v", rowCalls, statementCalls, err)
	}
}
