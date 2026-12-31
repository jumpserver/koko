package engine

import (
	"context"
	"database/sql"
	"errors"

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
		batch.Queue(postgresConsoleIdentity)
		sent = true
		results := c.SendBatch(ctx, &batch)
		tag, readErr := results.Exec()
		if readErr == nil && tag.String() != "SET" {
			readErr = errors.New("PostgreSQL search path was not applied")
		}
		if readErr == nil {
			readErr = results.QueryRow().Scan(&current.Database, &current.Schema, &backend)
		}
		closeErr := results.Close()
		if readErr != nil {
			return readErr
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
