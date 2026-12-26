package engine

import (
	"context"
	"database/sql"
	"errors"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

const postgresConsoleIdentity = "SELECT pg_catalog.current_database(), COALESCE(pg_catalog.current_schema(),''), pg_catalog.pg_backend_pid()"

// These are the same two internal commands issued by initializeConsole.
// Batch only on a native, idle, as-yet unpublished PostgreSQL connection.
// Even a late error while draining ReadyForQuery must abort this checkout.
func initializePostgresSchema(ctx context.Context, conn *sql.Conn, requested sqlservice.Context) (current sqlservice.Context, backend int64, sent bool, err error) {
	return initializePostgresBatch(ctx, conn, requested, nil)
}

type postgresLeaseInit struct {
	read     *sqlservice.PostgresBrowseRead
	settings [7]string
	fallback bool
}

func (c *console) preparePostgresLease(ctx context.Context, l *browseLease, first *browseRequest) (bool, error) {
	init := &postgresLeaseInit{}
	if first != nil {
		if first.SourceResultID != "" || first.Action != "page" || first.Schema != l.scope.Schema || first.Table == "" {
			return false, nil
		}
		read, err := sqlservice.PreparePostgresBrowse(c.conn, l.scope, first.Table)
		if err != nil {
			return false, err
		}
		init.read = read
		var cancel context.CancelFunc
		ctx, cancel = sqlservice.MetadataContext(ctx, dialect.PostgreSQL)
		defer cancel()
	}
	current, id, sent, err := initializePostgresBatch(ctx, c.conn, l.scope, init)
	if err == nil && init.fallback {
		first.opened = &sqlservice.BrowseSnapshot{}
	}
	if err != nil || !sent {
		return sent, err
	}
	if current != l.scope || id <= 0 || l.backend != 0 && id != l.backend {
		return true, sourceContextChanged()
	}
	l.backend, c.backendID = id, id
	if first == nil {
		if init.settings[3] == "on" {
			c.browse.postgresSettings = pageContextJSON(init.settings[:])
		}
	} else {
		first.opened = &init.read.Snapshot
	}
	return true, nil
}

func initializePostgresBatch(ctx context.Context, conn *sql.Conn, requested sqlservice.Context, lease *postgresLeaseInit) (current sqlservice.Context, backend int64, sent bool, err error) {
	current = requested
	err = conn.Raw(func(raw any) error {
		pg, ok := rawDatabaseConn(raw).(*stdlib.Conn)
		if !ok {
			return nil
		}
		c := pg.Conn()
		pc := c.PgConn()
		if pc.IsClosed() || pc.IsBusy() || pc.TxStatus() != 'I' {
			return errors.New("PostgreSQL connection is not idle")
		}
		if pc.ParameterStatus("standard_conforming_strings") != "on" || pc.ParameterStatus("client_encoding") != "UTF8" || c.Config().DefaultQueryExecMode != pgx.QueryExecModeSimpleProtocol {
			return nil
		}
		var batch pgx.Batch
		batch.Queue("SET search_path TO " + quoteDatabaseIdentifier(requested.Schema, dialect.PostgreSQL))
		if lease != nil && lease.read == nil {
			// The edit path needs the full current settings, not just the
			// namespace. Read them with the cancellation identity.
			batch.Queue("SELECT " + postgresPageSettings + ", pg_catalog.pg_backend_pid()")
		} else {
			batch.Queue(postgresConsoleIdentity)
			if lease != nil {
				batch.Queue(lease.read.SQL, lease.read.Args...)
			}
		}
		sent = true
		results := c.SendBatch(ctx, &batch)
		tag, readErr := results.Exec()
		if readErr == nil && tag.String() != "SET" {
			readErr = errors.New("PostgreSQL search path was not applied")
		}
		if readErr == nil && lease != nil && lease.read == nil {
			v := &lease.settings
			readErr = results.QueryRow().Scan(&v[0], &v[1], &v[2], &v[3], &v[4], &v[5], &v[6], &backend)
			current.Database, current.Schema = v[0], v[1]
		} else if readErr == nil {
			readErr = results.QueryRow().Scan(&current.Database, &current.Schema, &backend)
		}
		var catalogErr error
		if readErr == nil && lease != nil && lease.read != nil {
			var rows pgx.Rows
			rows, catalogErr = results.Query()
			if catalogErr == nil {
				catalogErr = lease.read.Scan(rows)
				rows.Close()
				if catalogErr == nil {
					catalogErr = rows.Err()
				}
			}
		}
		closeErr := results.Close()
		if readErr != nil {
			return readErr
		}
		if catalogErr != nil {
			// Failure of an optional directory statement rolls back the
			// implicit SET too. Only after a confirmed idle ReadyForQuery can
			// checkout reapply SET and use the existing restricted catalog path.
			if lease.read.OptionalCatalogError(catalogErr) && current == requested && !pc.IsClosed() && !pc.IsBusy() && pc.TxStatus() == 'I' && ctx.Err() == nil && (closeErr == nil || errors.Is(closeErr, catalogErr)) {
				lease.fallback = true
				sent = false
				return nil
			}
			return catalogErr
		}
		if closeErr != nil {
			return closeErr
		}
		if pc.IsClosed() || pc.IsBusy() || pc.TxStatus() != 'I' {
			return errors.New("PostgreSQL initialization did not finish idle")
		}
		return ctx.Err()
	})
	return current, backend, sent, err
}

// Prepare only a generated, fully qualified initial table read. Reuse the
// exact session scanner used by SQL execution and keep the worker's live
// relation check. No user statement has run when falling back.
func (c *console) prepareMySQLLease(ctx context.Context, l *browseLease, first *browseRequest) (bool, error) {
	ctx, cancel := sqlservice.MetadataContext(ctx, dialect.MySQL)
	defer cancel()
	rows, err := sqlservice.QueryMySQLBrowse(ctx, c.conn, l.scope, first.Table)
	if err != nil {
		// Some proxies omit an optional session variable. Only a direct
		// 1193 at query start on a new, idle reader can return to the
		// original initialization. A mid-stream error is never retried.
		server, ok := err.(*mysql.MySQLError)
		if ok && server.Number == 1193 && rows == nil && l.backend == 0 && c.conn == l.conn && ctx.Err() == nil {
			if tx, probeErr := driverTransactionState(c); probeErr == nil && tx == editTxIdle && ctx.Err() == nil {
				return false, nil
			}
		}
		return false, err
	}
	if rows == nil {
		if state, err := driverTransactionState(c); err != nil || state != editTxIdle {
			return false, sourceContextChanged()
		}
		// Original session initialization and full visibility checks.
		first.opened = &sqlservice.BrowseSnapshot{}
		return false, nil
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return false, err
		}
		return false, sourceContextChanged()
	}
	var section int
	var skip any
	state, err := scanMySQLSession(rows, &section, &skip, &skip, &skip, &skip, &skip, &skip, &skip)
	if err != nil {
		return false, err
	}
	if section != -1 || state.scope != l.scope || state.server == "" || state.backendID <= 0 ||
		l.backend != 0 && (state.backendID != l.backend || state.fingerprint != l.settings) {
		return false, sourceContextChanged()
	}
	opened, err := sqlservice.ScanMySQLBrowseBody(rows, l.scope, first.Table)
	if err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if tx, err := driverTransactionState(c); err != nil || tx != editTxIdle {
		return false, sourceContextChanged()
	}
	if !mysqlPointServer(state.server) {
		l.legacyMySQL = true
		return false, nil
	}
	l.backend, c.backendID, c.initialMySQL = state.backendID, state.backendID, &state
	first.opened = &opened
	return true, nil
}
