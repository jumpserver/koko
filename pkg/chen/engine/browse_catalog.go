package engine

import (
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

// Only a dedicated, single-use PostgreSQL pool created for the resource tree.
// Capture the grant generation before dialing, never after a possible lock.
func (s *session) catalogReader(db *sql.DB, scope catalogScope) *browseLease {
	if s.grant.Dialect() != dialect.PostgreSQL || scope.operation != "objects" || scope.collection != "" ||
		scope.kind != "table" || scope.database == "" || scope.schema == "" || scope.query != "" || scope.cursor != "" {
		return nil
	}
	pool := &s.browsers
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.count != 0 || s.grant.Check() != nil {
		return nil
	}
	return &browseLease{
		scope: sqlservice.Context{Database: scope.database, Schema: scope.schema},
		grant: s.grant, owned: db, epoch: pool.epoch, created: time.Now(),
	}
}

// The catalog request has finished reading, auditing and delivering its page.
// Transfer both the dedicated pool and its checked-out connection, or neither.
// No new checkout, cleanup round trip or background work on a tree-only visit.
func (s *session) offerCatalogReader(ctx context.Context, l *browseLease, items []sqlservice.CatalogRelation) bool {
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		if item.Database != l.scope.Database || item.Schema != l.scope.Schema || item.Kind != "table" {
			return false
		}
	}
	if ctx.Err() != nil || s.ctx.Err() != nil || l.grant != s.grant || l.grant.Check() != nil {
		return false
	}
	err := l.conn.Raw(func(raw any) error {
		managed, ok := raw.(interface{ managedConn() *databaseConn })
		if !ok || !managed.managedConn().IsValid() {
			return driver.ErrBadConn
		}
		pg, ok := rawDatabaseConn(raw).(*stdlib.Conn)
		if !ok {
			return driver.ErrBadConn
		}
		c := pg.Conn()
		pc, cfg := c.PgConn(), c.Config()
		grant := l.grant.Config
		if pc.IsClosed() || pc.IsBusy() || pc.TxStatus() != 'I' || pc.PID() == 0 ||
			cfg.DefaultQueryExecMode != pgx.QueryExecModeSimpleProtocol ||
			cfg.Database != l.scope.Database || cfg.User != grant.User || cfg.Host != grant.Host || cfg.Port != uint16(grant.Port) ||
			pc.ParameterStatus("client_encoding") != "UTF8" || pc.ParameterStatus("standard_conforming_strings") != "on" {
			return driver.ErrBadConn
		}
		// Same dialer, TLS and cancellation configuration as a regular reader.
		// Keep the negotiated transport, including any TLS layer, intact.
		transport := pc.Conn()
		if secure, ok := transport.(*tls.Conn); ok {
			transport = secure.NetConn()
		}
		socket, ok := transport.(*databaseSocket)
		if !ok || socket.http {
			return driver.ErrBadConn
		}
		tracked, ok := socket.Conn.(*registeredDatabaseTransport)
		if !ok || tracked.sockets != managed.managedConn().sockets {
			return driver.ErrBadConn
		}
		// The only catalog-specific difference on the existing PG transport
		// is its two-hour renewing read deadline. Don't erase driver deadlines.
		read := &socket.read
		read.mu.Lock()
		defer read.mu.Unlock()
		if read.limit != catalogSocketReadTimeout || !read.explicit.IsZero() {
			return driver.ErrBadConn
		}
		read.limit, read.idle = regularPool.readTimeout(), time.Time{}
		if err := read.apply(socket.Conn.SetReadDeadline); err != nil {
			return driver.ErrBadConn
		}
		l.backend = int64(pc.PID())
		return nil
	})
	if err != nil {
		return false
	}
	pool := &s.browsers
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.count != 0 || ctx.Err() != nil || !pool.keepLocked(l, s.ctx) {
		return false
	}
	l.catalogReader = true
	pool.count++
	return true
}

// Reset only on actual demand. The following checked SET + identity + catalog
// batch on this same reader also verifies the backend before query admission.
func (l *browseLease) resetCatalogReader(ctx context.Context) error {
	err := l.conn.Raw(func(raw any) error {
		pg, ok := rawDatabaseConn(raw).(*stdlib.Conn)
		if !ok {
			return driver.ErrBadConn
		}
		pc := pg.Conn().PgConn()
		idle := func() bool {
			return !pc.IsClosed() && !pc.IsBusy() && pc.TxStatus() == 'I' && int64(pc.PID()) == l.backend
		}
		if !idle() || ctx.Err() != nil {
			return driver.ErrBadConn
		}
		tag, err := pg.Conn().Exec(ctx, "DISCARD ALL")
		if err != nil || tag.String() != "DISCARD ALL" || !idle() {
			return driver.ErrBadConn
		}
		return ctx.Err()
	})
	if err == nil {
		l.catalogReader = false
	}
	return err
}
