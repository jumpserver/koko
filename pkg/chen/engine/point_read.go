package engine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"regexp"
	"strings"

	"github.com/jumpserver/koko/pkg/chen/core"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

// Narrower than the parser's admission. In particular, never batch a script,
// a function call, an alias, or a command needing approval or source masking.
const pointName = "[a-zA-Z_][a-zA-Z_0-9]*"

var directPoint = regexp.MustCompile(`^(?i:select)\s+` + pointName + `(?:\s*,\s*` + pointName + `)*\s+(?i:from)\s+(?:` +
	pointName + `\.)?` + pointName + `\s+(?i:where)\s+` + pointName + `\s*=\s*[0-9]+;?$`)

// Once a console has run anything outside this narrow grammar (including
// user DDL, a procedure or an edit), stay on the usual path until reconnect.
// Do not infer that temporary objects or other session changes were undone.
type pointHistory uint8

const (
	pointFresh pointHistory = iota
	pointVerified
	pointOpaque
)

func (h pointHistory) permits(d dialect.ID, initial *mysqlSessionState) bool {
	if h != pointFresh && h != pointVerified {
		return false
	}
	if d == dialect.MySQL && h == pointFresh {
		return initial != nil && mysqlPointServer(initial.server)
	}
	return d == dialect.MySQL || d == dialect.Oracle || d == dialect.PostgreSQL
}

// One previous read per pinned SQL console. The key only limits when to
// combine work. It cannot authorize a statement, bind a result, or establish
// the current session settings. Only Oracle owns a live driver handle.
type pointKey struct {
	shape [sha256.Size]byte
	conn  *sql.Conn
	grant *core.Grant
	tx    *TransactionView
	scope *sqlservice.Context
}

type pointSlot struct {
	key    pointKey
	handle interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		Close() error
	}
}

func (v *Server) preparePointRead(s *session, c *console, e *execution, history pointHistory, initial *mysqlSessionState) (*pointSlot, *pointProof, error) {
	slot, proof := v.planPointRead(s, c, e, history, initial)
	if slot != c.pointLease {
		if err := c.releasePointLease(s); err != nil {
			return nil, nil, err
		}
	}
	return slot, proof, nil
}

// First use and changes of shape execute the original SQL with normal
// source checks. A successful publication can arm the next use. An error,
// cancellation, unrelated statement or edit invalidates the prior history.
func (v *Server) planPointRead(s *session, c *console, e *execution, history pointHistory, initial *mysqlSessionState) (*pointSlot, *pointProof) {
	d := s.grant.Dialect()
	tx := c.transaction.Load()
	_, managed := v.provider.(*core.CoreProvider)
	if !managed || !history.permits(d, initial) || c.conn == nil || c.closed.Load() || c.lost.Load() ||
		tx == nil || !tx.Supported || tx.Revision == 0 || tx.Manual || tx.State != "idle" ||
		c.manual || c.manualTx != nil || s.grant.HasDataMasking() ||
		e.consoleMode || e.queryPage != nil || e.browse != nil || e.objectPlan != nil || e.planMode != "" || e.export != nil ||
		e.submitReview || e.confirmWarnings || e.transactionAction != "" || e.edit != nil || e.cancelRequested.Load() ||
		len(e.sql) > 1024 || !directPoint.MatchString(e.sql) || !pointPredicate.MatchString(e.sql) {
		return nil, nil
	}
	if d == dialect.MySQL {
		if c.backendID <= 0 || initial != nil && initial.backendID != c.backendID {
			return nil, nil
		}
		if state, err := editTransactionState(e.ctx, c, d); err != nil || state != editTxIdle {
			return nil, nil
		}
	}
	if d == dialect.Oracle && (!strings.Contains(e.sql, ".") || c.sockets == nil || !c.sockets.valid() || !oraclePointServer(c.conn)) {
		return nil, nil
	}
	// The anchored grammar permits exactly one '=' followed by decimal digits.
	i := strings.LastIndexByte(e.sql, '=')
	key := pointKey{shape: sha256.Sum256([]byte(e.sql[:i+1])), conn: c.conn, grant: s.grant, tx: tx, scope: c.selectedContext.Load()}
	if history == pointFresh || c.pointLease == nil || c.pointLease.key != key {
		return &pointSlot{key: key}, nil
	}
	if d == dialect.PostgreSQL {
		return c.pointLease, nil
	}
	p := v.planPointProof(s, c, e)
	if p == nil {
		return nil, nil
	}
	return c.pointLease, p
}

func oraclePointServer(conn *sql.Conn) bool {
	var supported bool
	err := conn.Raw(func(raw any) error {
		if server, ok := rawDatabaseConn(raw).(interface{ SupportsChenReadCursor() bool }); ok {
			supported = server.SupportsChenReadCursor()
		}
		return nil
	})
	return err == nil && supported
}

// Checked on private rows before publishing. Do not learn a shape from a
// fallback edit lookup, an unverified relation, a view or a complex column.
func (l *pointSlot) accepts(d dialect.ID, e *execution, projection *resultProjection, results []*Result) bool {
	p := e.querySource
	if l.key.grant.Dialect() != d || p == nil || p.query == nil || p.query.Dialect != d || p.original != e.sql || p.context == "" || !p.view.Supported || p.view.RequiresReexecution ||
		len(e.policyWarnings) != 0 || len(e.confirmationDecisions) != 0 || projection == nil ||
		len(results) != 1 || results[0].Truncated || len(results[0].Rows) != 1 || results[0].editSource == nil ||
		!results[0].editSourceBound || results[0].editSourceError != "" || !projection.matches(results[0].Columns) {
		return false
	}
	e.mu.RLock()
	reviewed := e.view.Review != nil
	e.mu.RUnlock()
	if reviewed || projection.source.Star || projection.source.Alias != "" || len(projection.columns) == 0 ||
		len(results[0].Columns) > 16 {
		return false
	}
	predicate := pointPredicate.FindStringSubmatch(e.sql)
	if predicate == nil {
		return false
	}
	numeric := false
	for _, col := range results[0].Columns {
		if d == dialect.Oracle && col.DataType != "NUMBER" && col.DataType != "NCHAR" && col.DataType != "VARCHAR" && col.DataType != "CHAR" {
			return false
		}
		if !pointToken.MatchString(col.Name) || strings.EqualFold(col.Name, evidenceLabel) {
			return false
		}
		switch col.DataType {
		case "NUMBER", "NUMERIC", "DECIMAL", "BIGINT", "UNSIGNED BIGINT", "UNSIGNED INT", "INT", "SMALLINT", "INT2", "INT4", "INT8":
			numeric = numeric || strings.EqualFold(col.Name, predicate[1])
		case "NCHAR", "VARCHAR", "CHAR", "TEXT", "BPCHAR":
		default:
			return false
		}
	}
	return numeric
}
