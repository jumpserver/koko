package engine

import (
	"context"
	"slices"

	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

// The ordinary worker check precedes command approval. A reviewer or
// warning prompt can keep the pinned connection waiting while the catalog
// changes. Re-read the exact target under the existing execution deadline,
// without restoring a different namespace or rebuilding the approved SQL.
func (e *execution) recheckBrowseAfterWait(s *session, c *console, d dialect.ID) error {
	if d != dialect.MySQL && d != dialect.PostgreSQL && d != dialect.Oracle {
		return nil
	}
	e.mu.RLock()
	reviewed := e.view.Review != nil || len(e.confirmationDecisions) != 0
	e.mu.RUnlock()
	// Request flags alone do not indicate an actual approval or warning.
	// Core reports review outcomes via OnReview, including preconfirmed requests.
	if !reviewed && len(e.policyWarnings) == 0 {
		return nil
	}
	check := func() error {
		if e.cancelRequested.Load() {
			return context.Canceled
		}
		if c.lost.Load() || c.closed.Load() {
			return &APIError{"connection_lost", "Open a new console; connection state was lost"}
		}
		if err := s.grant.Check(); err != nil {
			return &APIError{"session_unavailable", err.Error()}
		}
		return e.ctx.Err()
	}
	if err := check(); err != nil {
		return err
	}
	p := e.browse.plan
	if p == nil || p.context == "" || !p.view.Supported {
		return sourceContextChanged()
	}
	old := p.table
	if old.Database == "" || old.Schema == "" || old.Table == "" || len(old.Columns) == 0 ||
		old.Database != p.view.Database || old.Schema != p.view.Schema || old.Table != p.view.Table ||
		(old.View || p.view.RequiresReexecution) && !p.reexecutionConfirmed {
		return browseSourceChanged()
	}
	if d == dialect.MySQL {
		live, err := readMySQLSession(e.ctx, c.conn)
		if err != nil {
			return err
		}
		if live.fingerprint != p.context || live.options != p.options || live.backendID != c.backendID {
			return sourceContextChanged()
		}
	}
	scope := sqlservice.Context{Database: old.Database, Schema: old.Schema}
	now, err := sqlservice.OpenBrowseTable(e.ctx, c.conn, d, scope, old.Schema, old.Table)
	if err != nil {
		return err
	}
	if d != dialect.MySQL && (len(now.Settings) == 0 || pageContextJSON(now.Settings) != p.context) {
		return sourceContextChanged()
	}
	if old.Database != now.Database || old.Schema != now.Schema || old.Table != now.Table ||
		old.View != now.View || !slices.Equal(old.Columns, now.Columns) || !slices.Equal(old.PrimaryKey, now.PrimaryKey) {
		return browseSourceChanged()
	}
	return check()
}
