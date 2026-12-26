package engine

import (
	"context"
	"database/sql"
	"errors"

	goora "github.com/sijms/go-ora/v2"
)

// A failed acquisition or query is terminal for this execution. In
// particular a canceled call never falls back to a second QueryContext.
func (l *pointSlot) query(ctx context.Context, p *pointProof) (*sql.Rows, error) {
	if l.handle == nil {
		h, err := goora.NewChenReadCursor(l.key.conn, rawDatabaseConn)
		if err != nil {
			return nil, err
		}
		l.handle = h
	}
	return l.handle.QueryContext(ctx, p.physical, p.args...)
}

// Close with the same bounded socket budget as all driver cleanup. No
// worker may change session state or start a transaction on an uncertain
// cursor. Physical teardown also calls Close as a last line of defense.
func (c *console) releasePointLease(s *session) error {
	l := c.pointLease
	c.pointLease = nil
	if l == nil || l.handle == nil {
		return nil
	}
	if err := c.sockets.runCleanup(l.handle.Close); err != nil {
		if !c.closed.Load() && !c.lost.Load() {
			invalidateEditConnection(s, c)
		}
		return errors.New("Oracle read cursor cleanup was not confirmed")
	}
	return nil
}
