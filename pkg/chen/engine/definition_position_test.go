package engine

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

func TestDefinitionErrorPosition(t *testing.T) {
	const sent = "SELECT 中文"
	for _, tc := range []struct {
		name, action, draft, sql string
		err                      error
		want                     int
	}{
		{"same definition", "create", sent, sent, &pgconn.PgError{Position: 8}, 8},
		{"trimmed statement", "edit", "\u3000\n" + sent + ";\n", sent, &pgconn.PgError{Position: 9}, 11},
		{"another statement", "edit", "SELECT 1;" + sent, sent, &pgconn.PgError{Position: 8}, 0},
		{"generated SQL", "edit", sent, "SELECT 3", &pgconn.PgError{Position: 2}, 0},
		{"internal query", "edit", sent, sent, &pgconn.PgError{InternalQuery: sent, InternalPosition: 8}, 0},
		{"invalid position", "edit", sent, sent, &pgconn.PgError{Position: 100}, 0},
		{"routine call", "invoke", sent, sent, &pgconn.PgError{Position: 8}, 0},
		{"no native error", "edit", sent, sent, errors.New("execution unknown"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := definitionErrorPosition(sqlservice.ObjectPlanRequest{Action: tc.action, Definition: tc.draft}, tc.sql, tc.err); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}
