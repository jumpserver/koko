package engine

import (
	"context"
	"strings"

	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

// Called only on fresh table checkout. Keep the login-owner probe, DBA,
// result-bound, and edit paths on the ordinary session initialization.
func (c *console) prepareOracleLease(ctx context.Context, s *session, l *browseLease, first *browseRequest) (bool, error) {
	cfg, scope := s.grant.Config, l.scope
	if cfg.OracleSYSDBA || cfg.User == "" || strings.EqualFold(cfg.User, scope.Schema) ||
		scope.Database == "" || scope.Database != cfg.Database || scope.Schema == "" ||
		first.Schema != scope.Schema || first.Table == "" || first.Action != "page" ||
		first.SourceResultID != "" || first.Offset != 0 || first.Where != "" || first.Filter != nil || len(first.Sort) != 0 {
		return false, nil
	}
	// As in initializeConsole, wait for the SET and its synchronous close.
	if _, err := c.conn.ExecContext(ctx, "ALTER SESSION SET CURRENT_SCHEMA = "+quoteDatabaseIdentifier(scope.Schema, dialect.Oracle)); err != nil {
		return true, err
	}
	if ctx.Err() != nil || c.closed.Load() || c.lost.Load() || !s.browsers.current(l) || s.grant.Check() != nil {
		return true, sourceContextChanged()
	}
	// Use the same qualified directory on the first and subsequent default pages.
	withKeys := (first.PageSize == 0 || first.PageSize == 50) && !first.SubmitReview && !first.ConfirmWarnings
	opened, err := sqlservice.OpenOracleBrowseLease(ctx, c.conn, scope, first.Table, withKeys)
	if err != nil {
		return true, err
	}
	first.opened = opened
	return true, nil
}
