package go_ora

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"github.com/sijms/go-ora/v2/configurations"
)

// ChenReadCursor owns one server handle on a dedicated, autocommit sql.Conn.
// The owner must authorize each scalar SELECT, close each Rows, then Close
// the cursor and check the error before changing sessions or returning conn.
// Never use it for arbitrary user SQL or across a transaction boundary.
type ChenReadCursor struct {
	conn   *sql.Conn
	unwrap func(any) any
}

type chenCursorKey struct{}

// Access is serialized by database/sql, including Rows.Close on cancellation.
// Do not keep any statement, SQL, bind, result, metadata or context here.
type chenCursorSlot struct {
	owner *ChenReadCursor
	id    int
	busy  bool
}

var errChenCursorBusy = errors.New("Oracle read cursor is in use")

// SupportsChenReadCursor checks the negotiated protocol and session state
// without I/O. Call inside sql.Conn.Raw. An idle owner remains eligible. The
// caller must independently check ownership, authorization and query shape.
func (conn *Connection) SupportsChenReadCursor() bool {
	if conn == nil || conn.State != Opened || conn.bad || !conn.autoCommit ||
		conn.chenCursor.busy || conn.dBVersion == nil || conn.dBVersion.MajorVersion != 23 {
		return false
	}
	cfg, s := conn.connOption, conn.session
	return cfg != nil && cfg.JSONAsText && cfg.Lob == configurations.STREAM &&
		s != nil && s.Connected && s.TTCVersion == 16 && s.HasEOSCapability && s.HasFSAPCapability
}

// NewChenReadCursor accepts the connection wrapper's native driver accessor.
// Use nil for an unwrapped connection. All queries still use sql.Conn, so
// row cleanup and cancellation remain under the caller's normal wrappers.
func NewChenReadCursor(conn *sql.Conn, unwrap func(any) any) (*ChenReadCursor, error) {
	if conn == nil {
		return nil, errors.New("Oracle read cursor requires a dedicated connection")
	}
	c := &ChenReadCursor{conn: conn, unwrap: unwrap}
	err := conn.Raw(func(raw any) error {
		physical := c.physical(raw)
		if physical == nil || physical.State != Opened || physical.bad || !physical.autoCommit ||
			physical.connOption.Lob != configurations.STREAM {
			return errors.New("Oracle read cursor requires an active autocommit connection")
		}
		if physical.chenCursor.owner != nil {
			return errChenCursorBusy
		}
		physical.chenCursor.owner = c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (c *ChenReadCursor) physical(raw any) *Connection {
	if c.unwrap != nil {
		raw = c.unwrap(raw)
	}
	conn, _ := raw.(*Connection)
	return conn
}

// QueryContext sends the original SQL with parse, execute and describe on
// every call, even for identical text. There is no retry or cached metadata.
func (c *ChenReadCursor) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return c.conn.QueryContext(context.WithValue(ctx, chenCursorKey{}, c), query, args...)
}

func (c *ChenReadCursor) Close() error {
	var closeErr error
	err := c.conn.Raw(func(raw any) error {
		conn := c.physical(raw)
		if conn == nil {
			return driver.ErrBadConn
		}
		if conn.chenCursor.owner != c {
			return nil
		}
		if conn.chenCursor.busy {
			return errChenCursorBusy
		}
		closeErr = conn.closeChenCursor()
		if closeErr != nil {
			// Discard the physical connection on unconfirmed cleanup.
			return driver.ErrBadConn
		}
		return nil
	})
	if closeErr != nil {
		return closeErr
	}
	return err
}

func (conn *Connection) closeChenCursor() error {
	id := conn.chenCursor.id
	conn.chenCursor = chenCursorSlot{}
	if id != 0 {
		if err := (&defaultStmt{connection: conn, cursorID: id}).Close(); err != nil {
			conn.setBad()
			return err
		}
	}
	if conn.bad {
		return driver.ErrBadConn
	}
	return nil
}

func (conn *Connection) queryChenCursor(ctx context.Context, owner *ChenReadCursor, query string, args []driver.NamedValue) (driver.Rows, error) {
	slot := &conn.chenCursor
	if slot.owner != owner || !conn.autoCommit || conn.bad {
		return nil, errors.New("Oracle read cursor is unavailable")
	}
	if slot.busy {
		return nil, errChenCursorBusy
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stmt := NewStmt(query, conn)
	sqlText := strings.TrimSpace(query)
	if stmt.stmtType != SELECT || stmt._hasReturnClause || len(sqlText) < 7 ||
		!strings.EqualFold(sqlText[:6], "SELECT") || !strings.ContainsRune(" \t\r\n", rune(sqlText[6])) {
		return nil, errors.New("Oracle read cursor requires a scalar SELECT")
	}
	old := slot.id
	stmt.cursorID, stmt.chenSlot, stmt.autoClose = old, slot, true
	slot.id, slot.busy = 0, true
	rows, err := stmt.QueryContext(ctx, args)
	if err == nil && len(stmt.columns) == 0 {
		conn.setBad()
		err = errors.New("Oracle read cursor did not return column metadata")
	}
	if old != 0 && stmt.cursorID != old {
		// We cannot account for the original ID. Never reuse this session.
		conn.setBad()
		if err == nil {
			err = errors.New("Oracle did not reuse the requested cursor")
		}
	}
	if err != nil {
		closeErr := stmt.Close()
		if closeErr != nil {
			return nil, fmt.Errorf("%w (Oracle cursor cleanup: %v)", err, closeErr)
		}
		return nil, err
	}
	return rows, nil
}

func (stmt *defaultStmt) returnChenCursor() bool {
	slot := stmt.chenSlot
	stmt.chenSlot = nil
	slot.busy = false
	if !stmt.chenEOF || stmt._hasMoreRows || stmt.cursorID == 0 ||
		stmt.chenQueryContext.Err() != nil || stmt.connection.bad ||
		len(stmt.temporaryLobs) != 0 || len(stmt.multiSet) != 0 ||
		stmt._hasBLOB || stmt._hasLONG || stmt._hasJSON {
		return false
	}
	// The width estimator stops at its byte budget. A saturated estimate
	// cannot prove the remaining columns are safe to retain.
	plan := chenFetchPlan{budget: chenFetchBytes}
	if width := plan.rowWidth(stmt.columns, false); width == 0 || width >= plan.budget {
		return false
	}
	slot.id, stmt.cursorID = stmt.cursorID, 0
	return true
}

// A forgotten owner must never leak its cursor into a subsequent pool lease.
func (conn *Connection) IsValid() bool {
	return !conn.bad && conn.chenCursor.owner == nil
}
