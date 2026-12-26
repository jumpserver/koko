package engine

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/jumpserver/koko/pkg/chen/core"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

// Table tabs own their result versions, queue and cancellation, not a login.
// Only the current operation may attach a physical connection under console.mu.
type browseUse struct {
	lease            *browseLease
	worker           bool
	postgresSettings string // captured with SET for this metadata or save lease only
}

type browseLease struct {
	conn           *sql.Conn
	owned          *sql.DB
	scope          sqlservice.Context
	grant          *core.Grant
	epoch          uint64
	settings       string
	catalogReader  bool // newly transferred PostgreSQL reader, reset before first use
	legacyMySQL    bool // a non-native banner on this physical connection
	backend        int64
	created, until time.Time
}

// One reader can stay warm between operations. A second slot permits a slow
// table and another tab to progress independently. Include connecting, retiring
// and editing connections in the same bound. Never wait with session.mu held.
type browsePool struct {
	mu       sync.Mutex
	idle     *browseLease
	cleaning *browseLease // finished read, protocol cleanup in progress
	count    int
	changed  chan struct{}
	epoch    uint64
}

func (p *browsePool) signal() {
	if p.changed != nil {
		close(p.changed)
		p.changed = nil
	}
}

func (p *browsePool) reserve(ctx context.Context, grant *core.Grant, scope sqlservice.Context, fresh bool) (*browseLease, error) {
	p.mu.Lock()
	epoch := p.epoch
	for {
		// Never continue a checkout admitted before a workbench lock,
		// even when the grant is restored by the time the waiter wakes.
		if epoch != p.epoch {
			p.mu.Unlock()
			return nil, context.Canceled
		}
		if err := grant.Check(); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		idle := p.idle
		if idle != nil && !fresh && idle.grant == grant && idle.scope == scope && idle.epoch == p.epoch && time.Now().Before(idle.until) {
			p.idle = nil
			p.mu.Unlock()
			return idle, nil
		}
		// Prefer an eligible reader finishing cleanup to a new login. A
		// running user statement never occupies this position.
		r := p.cleaning
		returning := r != nil && !fresh && r.grant == grant && r.scope == scope && r.epoch == p.epoch
		if p.count < 2 && (fresh || idle == nil && !returning) {
			p.count++
			l := &browseLease{scope: scope, grant: grant, epoch: p.epoch, created: time.Now()}
			p.mu.Unlock()
			return l, nil
		}
		if idle != nil {
			p.idle = nil
			p.mu.Unlock()
			p.drop(idle)
			p.mu.Lock()
			continue
		}
		if p.changed == nil {
			p.changed = make(chan struct{})
		}
		wait := p.changed
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
			p.mu.Lock()
		}
	}
}

func (p *browsePool) drop(l *browseLease) {
	if l.conn != nil {
		closeConsoleConnection(l.conn)
	}
	if l.owned != nil {
		_ = l.owned.Close()
	}
	p.mu.Lock()
	if p.cleaning == l {
		p.cleaning = nil
	}
	p.count--
	p.signal()
	p.mu.Unlock()
}

// The session monitor already owns a one-second tick. Revoke in-flight
// readers' eligibility too when a grant is locked or revoked.
func (p *browsePool) expire(invalidate bool) {
	p.mu.Lock()
	if invalidate {
		p.epoch++
		p.signal()
	}
	l := p.idle
	if l == nil || !invalidate && time.Now().Before(l.until) {
		p.mu.Unlock()
		return
	}
	p.idle = nil
	p.mu.Unlock()
	p.drop(l)
}

// Called after all console workers and metadata holders have drained. Expiry
// in the session monitor can still be closing the last connection.
func (p *browsePool) close() {
	p.expire(true)
	p.mu.Lock()
	for p.count > 0 {
		if p.changed == nil {
			p.changed = make(chan struct{})
		}
		wait := p.changed
		p.mu.Unlock()
		<-wait
		p.mu.Lock()
	}
	p.mu.Unlock()
}

func (p *browsePool) put(l *browseLease, ctx context.Context) {
	p.mu.Lock()
	kept := p.keepLocked(l, ctx)
	p.mu.Unlock()
	if !kept {
		p.drop(l)
	}
}

func (p *browsePool) keepLocked(l *browseLease, ctx context.Context) bool {
	now := time.Now()
	until := l.created.Add(2 * time.Minute)
	if l.epoch == p.epoch && p.idle == nil && now.Before(until) && ctx.Err() == nil && l.grant.Check() == nil {
		if t := now.Add(30 * time.Second); t.Before(until) {
			until = t
		}
		l.until = until
		if p.cleaning == l {
			p.cleaning = nil
		}
		p.idle = l
		p.signal()
		return true
	}
	return false
}

func browseScope(g *core.Grant, scope sqlservice.Context) (sqlservice.Context, bool) {
	if scope.Database == "" {
		scope.Database = g.Config.Database
	}
	if scope.Schema == "" {
		scope.Schema = g.Config.Schema
	}
	switch g.Dialect() {
	case dialect.MySQL:
		if scope.Schema != "" && scope.Database != scope.Schema {
			return scope, false
		}
		scope.Schema = scope.Database
	case dialect.PostgreSQL:
	case dialect.Oracle:
		if g.Config.OracleSYSDBA {
			return scope, false
		}
	default:
		return scope, false
	}
	return scope, scope.Database != "" && scope.Schema != ""
}

// The purpose is a restriction, never a proof of permission. In particular,
// reject ordinary SQL, EXPLAIN, object plans and editor catalog requests before
// any of those paths can access an unattached logical console.
func browseEndpoint(r *http.Request) bool {
	const path = apiPath + "/consoles/{cid}"
	switch r.Pattern {
	case "DELETE " + path, "GET " + path + "/transaction-state", "POST " + path + "/browse",
		"GET " + path + "/results/{rid}/edit", "POST " + path + "/results/{rid}/copy-sql",
		"POST " + path + "/results/{rid}/edits/preview", "POST " + path + "/edits/{pid}/apply":
		return true
	}
	return false
}

func (p *browsePool) current(l *browseLease) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return l.epoch == p.epoch
}

func (c *console) checkoutBrowse(parent context.Context, s *session, save bool) error {
	return c.checkoutTable(parent, s, save, nil)
}

func (c *console) checkoutTable(parent context.Context, s *session, save bool, first *browseRequest) error {
	if c.conn != nil || c.browse.lease != nil || c.manual || c.manualTx != nil || c.pointLease != nil {
		return errors.New("table operation already owns a connection")
	}
	ctx, cancel := context.WithTimeout(parent, databaseCheckoutTimeout)
	defer cancel()
	l, err := s.browsers.reserve(ctx, s.grant, c.context, save)
	if err != nil {
		return err
	}
	c.browse.lease = l
	if err = c.attachBrowse(ctx, s, l, first); err != nil || ctx.Err() != nil || !s.browsers.current(l) || s.grant.Check() != nil || c.closed.Load() || c.lost.Load() {
		c.releaseBrowse(s, false)
		if err != nil {
			return err
		}
		return errors.New("table connection unavailable")
	}
	return nil
}

func (c *console) attachBrowse(ctx context.Context, s *session, l *browseLease, first *browseRequest) error {
	d := s.grant.Dialect()
	cfg := s.grant.Config
	fresh := l.conn == nil
	if fresh {
		db, err := s.consoleDatabase(l.scope.Database)
		if err != nil {
			return err
		}
		if db != s.db {
			l.owned = db
		}
		l.conn, err = db.Conn(ctx)
		if err != nil {
			return err
		}
	}
	c.conn = l.conn
	if err := c.conn.Raw(func(raw any) error {
		if managed, ok := raw.(interface{ managedConn() *databaseConn }); ok {
			c.sockets = managed.managedConn().sockets
		}
		if valid, ok := raw.(driver.Validator); ok && !valid.IsValid() {
			return driver.ErrBadConn
		}
		return nil
	}); err != nil {
		return err
	}
	if d == dialect.Oracle && fresh && first != nil {
		if handled, err := c.prepareOracleLease(ctx, s, l, first); handled || err != nil {
			return err
		}
	}
	if d == dialect.MySQL && !l.legacyMySQL && l.scope.Database == cfg.Database && first != nil && first.Action == "page" &&
		first.SourceResultID == "" && first.Schema == l.scope.Schema && first.Table != "" {
		// This read uses only the qualified table. Conditions and sort keys
		// are validated against its columns later, never sent to the catalog.
		ready, err := c.prepareMySQLLease(ctx, l, first)
		if ready || err != nil {
			return err
		}
	}
	if d == dialect.PostgreSQL {
		if l.catalogReader {
			if err := l.resetCatalogReader(ctx); err != nil {
				return err
			}
		}
		sent, err := c.preparePostgresLease(ctx, l, first)
		if sent || err != nil {
			return err
		}
	}
	if fresh || d == dialect.PostgreSQL {
		scope, id, err := initializeConsole(ctx, c, cfg, l.scope)
		if err != nil {
			return err
		}
		if scope != l.scope || !fresh && id != l.backend {
			return sourceContextChanged()
		}
		l.backend = id
	} else if d == dialect.MySQL {
		state, err := readMySQLSession(ctx, l.conn)
		if err != nil {
			return err
		}
		if state.scope != l.scope || state.backendID != l.backend || state.fingerprint != l.settings {
			return sourceContextChanged()
		}
		c.initialMySQL = &state
	}
	// Oracle's return probe captures the full identity and settings. The
	// next catalog read or source-bound guard compares them again before
	// execution, so borrowing itself needs no extra query.
	c.backendID = l.backend
	return nil
}

func (c *console) releaseBrowse(s *session, clean bool) {
	l := c.browse.lease
	*c.browse = browseUse{}
	c.conn, c.sockets, c.initialMySQL, c.backendID = nil, nil, nil, 0
	if clean {
		s.browsers.put(l, s.ctx)
	} else {
		s.browsers.drop(l)
	}
}

// After audit, rows.Close, context restoration and cancellation handoff.
// A view, user predicate or custom query is never reusable. Metadata-only and
// edit leases are destroyed on completion. Never move a cursor or transaction.
func (c *console) finishBrowse(s *session, e *execution) {
	if c.browse == nil || c.browse.lease == nil {
		return
	}
	l := c.browse.lease
	ok := false
	defer func() { c.releaseBrowse(s, ok) }()
	if e.browse == nil || e.browse.plan == nil || e.export != nil || e.cancelRequested.Load() || e.deadlineExpired.Load() ||
		c.closed.Load() || c.lost.Load() || c.ctx.Err() != nil || s.grant.Check() != nil || c.manual || c.manualTx != nil || c.pointLease != nil ||
		c.currentContext() != l.scope || c.sockets != nil && !c.sockets.valid() {
		return
	}
	p := e.browse.plan
	v := e.snapshot()
	if v.Status != "succeeded" || v.AuditStatus != "recorded" || len(v.ResultIDs) != 1 || v.Review != nil ||
		p.action != "page" || p.table.View || !p.view.Supported || p.context == "" || p.view.Where != "" || p.view.Filter != nil ||
		p.table.Schema != l.scope.Schema || p.table.Database != l.scope.Database || l.settings != "" && l.settings != p.context {
		return
	}
	ctx, stop := context.WithTimeout(c.ctx, databaseCleanupTimeout)
	defer stop()
	d := s.grant.Dialect()
	if d == dialect.PostgreSQL || d == dialect.Oracle {
		pool := &s.browsers
		pool.mu.Lock()
		if pool.cleaning != nil || pool.idle != nil || pool.epoch != l.epoch {
			pool.mu.Unlock()
			return
		}
		pool.cleaning = l
		pool.mu.Unlock()
	}
	state, err := c.browseReturnState(ctx, d, p)
	if err != nil || state != editTxIdle {
		return
	}
	if d == dialect.PostgreSQL {
		// No user operations or pending transaction on this reader. Reset session
		// settings, prepared statements, temporary objects and advisory locks.
		if _, err = c.conn.ExecContext(ctx, "DISCARD ALL"); err != nil {
			return
		}
		if state, err = editTransactionState(ctx, c, d); err != nil || state != editTxIdle {
			return
		}
	}
	l.settings = p.context
	ok = ctx.Err() == nil && !c.closed.Load() && !c.lost.Load()
}

// Oracle READs can invoke policy functions or virtual columns. Apply the
// existing replay guard plus a permanent-table check to the same snapshot
// as the idle check. An unknown dictionary shape simply retires this reader.
func (c *console) browseReturnState(ctx context.Context, d dialect.ID, p *browsePlan) (editTxState, error) {
	if d != dialect.Oracle {
		return editTransactionState(ctx, c, d)
	}
	const check = "(CASE WHEN (" + oraclePageGuard + `)=1
 AND EXISTS (SELECT 1 FROM SYS.ALL_TABLES WHERE OWNER=:9 AND TABLE_NAME=:10 AND TEMPORARY='N')
 AND SYS.DBMS_TRANSACTION.LOCAL_TRANSACTION_ID IS NULL THEN 1 ELSE 0 END)`
	owner, name := p.table.Schema, p.table.Table
	args := append(oracleGuardArgs(owner, name), owner, name)
	facts, err := queryOraclePageFacts(ctx, c.conn, oracleIdentity+check+oracleSettings, args...)
	if err != nil || !facts.safe || len(facts.columns) != 0 || pageContextJSON(facts.settings) != p.context {
		return editTxUnknown, err
	}
	return driverTransactionState(c)
}

// Only a detached table tab can report idle without consulting a driver.
// A pending handoff is busy even before the worker starts its database work.
func consoleIdleState(ctx context.Context, c *console, d dialect.ID) (editTxState, error) {
	if c.browse == nil {
		return editTransactionState(ctx, c, d)
	}
	tx := c.transaction.Load()
	if c.conn != nil || c.browse.lease != nil || c.manual || c.manualTx != nil || c.lost.Load() || tx == nil || tx.State != "idle" {
		return editTxUnknown, nil
	}
	return editTxIdle, nil
}

// Called with session.mu on explicit reconnect. A lost tab can no longer
// supply an idle revision. Only release its detached handle, without changing
// the recorded outcome or touching another connection.
func (c *console) detachedLostBrowse() bool {
	if !c.lost.Load() || c.executionConflictLocked(true) || !c.mu.TryLock() {
		return false
	}
	defer c.mu.Unlock()
	tx := c.transaction.Load()
	return tx != nil && tx.State == "unknown" && c.conn == nil && c.browse.lease == nil && c.manualTx == nil
}
