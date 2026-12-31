package engine

import (
	"context"

	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

// statementOptions reads the parser settings from the connection that will
// execute the statement. Only the first statement after checkout can consume
// its initial snapshot. Earlier statements can change the current database
// and SQL mode, so a script must renew this snapshot at each boundary.
func (e *execution) statementOptions(c *console, d dialect.ID, initial *mysqlSessionState) (sqlservice.AnalyzeOptions, *mysqlSessionState, error) {
	if d == dialect.MySQL {
		if initial != nil {
			return initial.options, initial, nil
		}
		state, err := readMySQLSession(e.ctx, c.conn)
		if err == nil {
			return state.options, &state, nil
		}
		if e.cancelRequested.Load() {
			return sqlservice.AnalyzeOptions{}, nil, context.Canceled
		}
		if err != errMySQLSettingsUnavailable {
			return sqlservice.AnalyzeOptions{}, nil, err
		}
		// A compatible server can support parser settings without exposing
		// the extra identity and session values needed for replay.
	}
	opts, err := liveOptions(e.ctx, c, d)
	return opts, nil, err
}

func liveOptions(ctx context.Context, c *console, d dialect.ID) (sqlservice.AnalyzeOptions, error) {
	var o sqlservice.AnalyzeOptions
	if d.UsesMySQLSyntax() {
		var version string
		if err := c.conn.QueryRowContext(ctx, "SELECT @@session.sql_mode, VERSION()").Scan(&o.MySQLSQLMode, &version); err != nil {
			return o, err
		}
		o = mysqlAnalyzeOptions(o.MySQLSQLMode, version)
	}
	return o, nil
}

// analyzeInput runs after source and plan validation. Generated windows
// wrap an admitted AST with server-owned SQL. A dialect-specific EXPLAIN
// has its own validated grammar. Both still go through command policy with
// the original and generated SQL before dispatch.
func (e *execution) analyzeInput(d dialect.ID, text string, opts sqlservice.AnalyzeOptions) (sqlservice.Analysis, error) {
	switch {
	case e.objectPlan != nil:
		return sqlservice.AnalyzeObjectCommands(d, e.objectPlan.commands, opts)
	case e.queryPage != nil:
		return generatedRead(text, "select"), nil
	case e.planMode != "" && specialPlanDialect(d):
		return generatedRead(text, "explain"), nil
	case e.consoleMode:
		return sqlservice.AnalyzeConsole(d, text, opts)
	default:
		return sqlservice.AnalyzeForExecution(d, text, opts)
	}
}

func generatedRead(text, kind string) sqlservice.Analysis {
	return sqlservice.Analysis{Statements: []sqlservice.Statement{{SQL: text, Kind: kind, ReturnsRows: true}}}
}

func statementCommands(statement sqlservice.Statement) []string {
	return append([]string{statement.SQL}, statement.PolicySQL...)
}
