package engine

import (
	"testing"

	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

func TestPostgresObjectRenameTransaction(t *testing.T) {
	rename := &execution{objectPlan: &objectPlan{req: sqlservice.ObjectPlanRequest{Action: "rename"}}}
	for _, sql := range []string{
		"ALTER FUNCTION public.f(integer) RENAME TO g",
		"ALTER PROCEDURE public.p() RENAME TO q",
		"LOCK TABLE public.t IN SHARE ROW EXCLUSIVE MODE",
		"ALTER TRIGGER tr ON public.t RENAME TO tr2",
	} {
		cmd := sqlservice.ObjectCommands{Steps: []sqlservice.ObjectStep{{SQL: sql}}}
		analysis, err := sqlservice.AnalyzeObjectCommands(dialect.PostgreSQL, cmd, sqlservice.AnalyzeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		st := analysis.Statements[0]
		if implicit, control := objectTransactionRisk(rename, dialect.PostgreSQL, st); implicit || control {
			t.Errorf("%s must stay in the manual transaction", sql)
		}
		want, control := sqlservice.ManualTransactionRisk(dialect.PostgreSQL, st)
		if got, ctl := objectTransactionRisk(&execution{}, dialect.PostgreSQL, st); got != want || ctl != control {
			t.Errorf("ordinary SQL transaction handling changed for %s", sql)
		}
	}
	if implicit, _ := objectTransactionRisk(rename, dialect.MySQL, sqlservice.Statement{Kind: "alterevent"}); !implicit {
		t.Fatal("MySQL event rename must still require commit confirmation")
	}
}
