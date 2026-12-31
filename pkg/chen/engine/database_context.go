package engine

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/jumpserver/koko/pkg/chen/core"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

// The SQL parser and result paging must see the same physical session settings.
type mysqlSessionState struct {
	scope       sqlservice.Context
	options     sqlservice.AnalyzeOptions
	fingerprint string
	backendID   int64
}

// Older servers and compatible proxies can omit an optional session variable.
// Only an immediate server response is a capability signal. A failed scan,
// cancellation or a partially read result is a failure of this operation.
var errMySQLSettingsUnavailable = errors.New("optional MySQL session settings are unavailable")

func readMySQLSession(ctx context.Context, conn *sql.Conn) (mysqlSessionState, error) {
	row := conn.QueryRowContext(ctx, sqlservice.MySQLSessionSQL)
	if err := row.Err(); err != nil {
		if server, ok := err.(*mysql.MySQLError); ok && ctx.Err() == nil {
			switch server.Number {
			case 1193, 1142, 1143, 1227: // Unknown variable or insufficient privileges.
				return mysqlSessionState{}, errMySQLSettingsUnavailable
			}
		}
		return mysqlSessionState{}, err
	}
	var values [6]string
	var version string
	var backend int64
	if err := row.Scan(&values[0], &values[1], &values[2], &values[3], &values[4], &values[5], &version, &backend); err != nil {
		return mysqlSessionState{}, err
	}
	if version == "" || backend <= 0 {
		return mysqlSessionState{}, errors.New("invalid MySQL session identity")
	}
	fingerprint, _ := json.Marshal(values)
	return mysqlSessionState{
		scope:       sqlservice.Context{Database: values[0], Schema: values[0]},
		options:     mysqlAnalyzeOptions(values[2], version),
		fingerprint: string(fingerprint),
		backendID:   backend,
	}, nil
}

func mysqlAnalyzeOptions(mode, version string) sqlservice.AnalyzeOptions {
	return sqlservice.AnalyzeOptions{MySQLSQLMode: mode, MySQLVersion: dialect.MySQLCompatibilityNumber(version)}
}

func closeConsoleConnection(conn *sql.Conn) {
	// Pool resets do not consistently restore USE, search_path or
	// CURRENT_SCHEMA. Never hand a closed console to a new owner.
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

func connectionContext(ctx context.Context, conn *sql.Conn, d dialect.ID, configured sqlservice.Context) (sqlservice.Context, error) {
	current := configured
	var err error
	switch {
	case d.UsesMySQLSyntax():
		err = conn.QueryRowContext(ctx, "SELECT COALESCE(DATABASE(),'')").Scan(&current.Database)
		current.Schema = current.Database
	case d == dialect.PostgreSQL:
		err = conn.QueryRowContext(ctx, "SELECT current_database(), COALESCE(current_schema(),'')").Scan(&current.Database, &current.Schema)
	case d == dialect.SQLServer:
		err = conn.QueryRowContext(ctx, "SELECT DB_NAME(), COALESCE(SCHEMA_NAME(),'dbo')").Scan(&current.Database, &current.Schema)
	case d == dialect.ClickHouse:
		err = conn.QueryRowContext(ctx, "SELECT currentDatabase()").Scan(&current.Database)
		current.Schema = current.Database
	case d == dialect.DB2:
		err = conn.QueryRowContext(ctx, "VALUES (CURRENT SERVER, CURRENT SCHEMA)").Scan(&current.Database, &current.Schema)
	case d.UsesOracleSyntax():
		query := sqlservice.OracleCurrentSchemaSQL
		if d == dialect.Oracle {
			query = "SELECT SYS_CONTEXT('USERENV','CURRENT_SCHEMA') FROM SYS.DUAL"
		}
		err = conn.QueryRowContext(ctx, query).Scan(&current.Schema)
		if current.Database == "" {
			current.Database = current.Schema
		}
	default:
		return current, errors.New("unsupported database context")
	}
	return current, err
}

func initializeConsole(ctx context.Context, c *console, cfg core.ConnectionConfig, requested sqlservice.Context) (sqlservice.Context, int64, error) {
	d := dialect.ID(cfg.Dialect)
	conn := c.conn
	var err error
	if d == dialect.Dameng && cfg.Database == "" {
		// Dameng's catalog uses the login schema as its database label when
		// Core omits a database. A pooled console may have changed CURRENT_SCHEMA.
		if err = conn.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV','SESSION_USER') FROM DUAL").Scan(&cfg.Database); err != nil {
			return requested, 0, err
		}
	}
	if requested.Database == "" {
		requested.Database = cfg.Database
	}
	if requested.Schema == "" {
		requested.Schema = cfg.Schema
	}
	if d == dialect.MySQL {
		return initializeMySQL(ctx, c, cfg.Database, requested)
	}
	if requested.Database != "" {
		switch {
		case d.UsesMySQLSyntax() || d == dialect.SQLServer || d == dialect.ClickHouse:
			_, err = conn.ExecContext(ctx, "USE "+quoteDatabaseIdentifier(requested.Database, d))
		case d != dialect.PostgreSQL && requested.Database != cfg.Database:
			// Catalogs return the server's canonical name, which need not equal
			// the configured alias (Db2 folds names; Dameng may omit a database).
			// Verify against this connection before treating it as a switch.
			current, contextErr := connectionContext(ctx, conn, d, sqlservice.Context{Database: cfg.Database, Schema: cfg.Schema})
			if contextErr != nil {
				return requested, 0, contextErr
			}
			if requested.Database != current.Database {
				return requested, 0, unsupportedContext(d)
			}
		}
	}
	if err == nil && requested.Schema != "" {
		if d == dialect.PostgreSQL {
			current, backend, sent, batchErr := initializePostgresSchema(ctx, conn, requested)
			if sent || batchErr != nil {
				return current, backend, batchErr
			}
		}
		// The configured name is only a hint. Trust the effective schema from
		// the pinned session, including login triggers and quoted case. Other
		// owners still take the original ALTER followed by live verification.
		if d == dialect.Oracle && !cfg.OracleSYSDBA && strings.EqualFold(requested.Schema, cfg.User) {
			var actual string
			if err := conn.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV','CURRENT_SCHEMA') FROM SYS.DUAL").Scan(&actual); err != nil {
				return requested, 0, err
			}
			if actual == requested.Schema {
				if requested.Database == "" {
					requested.Database = actual
				}
				return requested, 0, nil
			}
		}
		quoted := quoteDatabaseIdentifier(requested.Schema, d)
		switch d {
		case dialect.PostgreSQL:
			_, err = conn.ExecContext(ctx, "SET search_path TO "+quoted)
		case dialect.Oracle, dialect.OceanBaseOracle:
			_, err = conn.ExecContext(ctx, "ALTER SESSION SET CURRENT_SCHEMA = "+quoted)
		case dialect.Dameng:
			_, err = conn.ExecContext(ctx, "SET SCHEMA "+quoted)
		case dialect.DB2:
			_, err = conn.ExecContext(ctx, "SET CURRENT SCHEMA "+quoted)
			// SQL Server's default schema belongs to the database principal. A UI
			// context is not allowed to ALTER USER merely to browse another schema.
		}
	}
	if err != nil {
		return requested, 0, err
	}
	// Read the effective namespace and cancellation ID from the same session.
	current := requested
	var backend int64
	switch {
	case d.UsesMySQLSyntax():
		err = conn.QueryRowContext(ctx, "SELECT COALESCE(DATABASE(),''), CONNECTION_ID()").Scan(&current.Database, &backend)
		current.Schema = current.Database
	case d == dialect.PostgreSQL:
		err = conn.QueryRowContext(ctx, postgresConsoleIdentity).Scan(&current.Database, &current.Schema, &backend)
	case d == dialect.OceanBaseOracle:
		err = conn.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV','CURRENT_SCHEMA'), USERENV('SID') FROM DUAL").Scan(&current.Schema, &backend)
		if current.Database == "" {
			current.Database = current.Schema
		}
	default:
		current, err = connectionContext(ctx, conn, d, requested)
	}
	return current, backend, err
}

// USE takes an identifier, not a parameter. Apply the same identifier
// bounds as console creation, then quote it as one database name.
func mysqlUseDatabase(name string) (string, error) {
	if name == "" || !validIdentifier(name) {
		return "", errors.New("invalid database name")
	}
	return "USE " + quoteDatabaseIdentifier(name, dialect.MySQL), nil
}

// initializeMySQL accounts for the database selected by the handshake. A
// successful USE is never repeated, even on the restricted metadata path.
func initializeMySQL(ctx context.Context, c *console, configured string, requested sqlservice.Context) (sqlservice.Context, int64, error) {
	selected := false
	selectDatabase := func() error {
		if selected || requested.Database == "" {
			return nil
		}
		command, err := mysqlUseDatabase(requested.Database)
		if err != nil {
			return err
		}
		_, err = c.conn.ExecContext(ctx, command)
		selected = err == nil
		return err
	}
	if requested.Database != configured {
		if err := selectDatabase(); err != nil {
			return requested, 0, err
		}
	}
	state, err := readMySQLSession(ctx, c.conn)
	if err == nil && !selected && requested.Database != "" && requested.Database != state.scope.Database {
		if err = selectDatabase(); err != nil {
			return requested, 0, err
		}
		state, err = readMySQLSession(ctx, c.conn)
	}
	if err == errMySQLSettingsUnavailable {
		if err = selectDatabase(); err != nil {
			return requested, 0, err
		}
		err = c.conn.QueryRowContext(ctx, "SELECT COALESCE(DATABASE(),''), CONNECTION_ID()").Scan(&state.scope.Database, &state.backendID)
		state.scope.Schema = state.scope.Database
	} else if err == nil {
		c.initialMySQL = &state
	}
	if err != nil {
		return requested, 0, err
	}
	if state.backendID <= 0 {
		return requested, 0, sourceContextChanged()
	}
	// Return the server's canonical name. Logical table checkout verifies
	// the exact leased scope, while SQL consoles display the effective name.
	return state.scope, state.backendID, nil
}
