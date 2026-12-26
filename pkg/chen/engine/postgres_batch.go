package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

func canBatchPostgresRead(c *console, e *execution, st sqlservice.Statement, q *sqlservice.QueryPageSQL, source sqlservice.EditableSource) bool {
	if c.pointLease == nil || c.manual || c.manualTx != nil || e.consoleMode ||
		e.queryPage != nil || e.browse != nil || e.objectPlan != nil || e.planMode != "" || e.export != nil ||
		e.submitReview || e.confirmWarnings || len(e.policyWarnings) != 0 || len(e.confirmationDecisions) != 0 ||
		st.Kind != "select" || st.MayWrite || !st.ReturnsRows || len(st.PolicySQL) != 0 || len(st.SQL) > 4096 ||
		e.sql != st.SQL || !directPoint.MatchString(st.SQL) || source.Star || len(source.Columns) == 0 ||
		len(q.Operators) != 1 || q.Operators[0] != "=" || len(q.Types)+len(q.Functions) != 0 {
		return false
	}
	e.mu.RLock()
	reviewed := e.view.Review != nil
	e.mu.RUnlock()
	if reviewed || c.conn == nil {
		return false
	}
	idle := false
	err := c.conn.Raw(func(raw any) error {
		if dc, ok := raw.(*directDatabaseConn); ok {
			if pg, ok := dc.directDatabaseCalls.(*stdlib.Conn); ok {
				pc := pg.Conn().PgConn()
				idle = !pc.IsClosed() && !pc.IsBusy() && pc.TxStatus() == 'I' &&
					strings.HasPrefix(pc.ParameterStatus("server_version"), "16.") &&
					pc.ParameterStatus("standard_conforming_strings") == "on" && pc.ParameterStatus("client_encoding") == "UTF8"
			}
		}
		return nil
	})
	return err == nil && idle
}

type postgresBatchKey struct{}

type postgresReadBatch struct {
	sql   string
	query *sqlservice.QueryPageSQL
	facts postgresProjectionFacts
	oid   uint32
}

// Only the engine's post-authorization context can select this branch.
// Batching keeps the original text separate and uses one Sync: a server
// error (including cancellation) in the first command skips the second.
func (c *directDatabaseConn) queryPostgresBatch(ctx context.Context, query string, args []driver.NamedValue, b *postgresReadBatch) (driver.Rows, error) {
	pg, ok := c.directDatabaseCalls.(*stdlib.Conn)
	if !ok || pg.Conn().PgConn().TxStatus() != 'I' || query != b.sql || len(args) != 0 {
		return nil, sourceContextChanged()
	}
	const proof = postgresRelationGuard + ", " + postgresPageSettings + ", " + postgresExpressionRisk + ", c.oid" + postgresProjectionSQL + "$4)"
	var commands pgconn.Batch
	// The only admitted expression is one equality operator. No user name
	// or value is interpolated into the catalog statement.
	commands.ExecParams(proof, [][]byte{[]byte("{}"), []byte("{=}"), []byte("{}"), []byte(postgresQualifiedName(b.query.Relations[0]))}, nil, nil, nil)
	commands.ExecParams(query, nil, nil, nil, nil)
	m := pg.Conn().TypeMap()
	results := pg.Conn().PgConn().ExecBatch(ctx, &commands)
	// Before a driver.Rows exists we own cleanup. A failed proof can
	// still have a full result behind it, so use the usual drain budget.
	drain := func() error { return c.sockets.runCleanup(results.Close) }
	if results.NextResult() {
		rows := pgx.RowsFromResultReader(m, results.ResultReader())
		valid := rows.Next() && rows.Scan(b.facts.targets(true, &b.oid)...) == nil && !rows.Next()
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, errors.Join(err, drain())
		}
		if !valid {
			b.oid = 0
		}
	}
	if !results.NextResult() {
		if err := drain(); err != nil {
			return nil, err
		}
		return nil, errors.New("PostgreSQL did not return the requested result")
	}
	rr := results.ResultReader()
	fields := rr.FieldDescriptions()
	if len(fields) == 0 || b.oid == 0 {
		return nil, errors.Join(errPageRelation, drain())
	}
	names := make([]string, len(fields))
	for i, fd := range fields {
		if fd.Format != pgtype.TextFormatCode || b.facts.safe && (fd.TableOID != b.oid || fd.TableAttributeNumber == 0) {
			return nil, errors.Join(sourceContextChanged(), drain())
		}
		names[i] = fd.Name
	}
	return &postgresBatchRows{m, results, rr, names}, nil
}

func (b *postgresReadBatch) bind(p *queryPagePlan, st sqlservice.Statement, projection *resultProjection) *resultProjection {
	projection.batch = nil
	q := b.query
	if err := b.facts.bind(projection); err != nil {
		// Keep the original context for explicitly confirmed reexecution
		// only. Neither a view nor a shadowed operator proves replay safety.
		var fallbackErr error
		q, fallbackErr = st.QueryPage(dialect.PostgreSQL, p.options, true)
		if fallbackErr != nil || b.facts.settings[3] != "on" {
			p.view.Reason = err.Error()
			return nil
		}
		p.view.RequiresReexecution = true
		projection = nil
	}
	p.query = q
	p.context = pageContextJSON(b.facts.settings[:])
	p.view.Supported, p.view.Ordered, p.view.ScopeID = true, q.Ordered, newID("qpage_")
	return projection
}

// Match pgx stdlib's text protocol conversion exactly. Numeric, arrays,
// extension values and unknown types remain text, including decimal scale.
type postgresBatchRows struct {
	types   *pgtype.Map
	results *pgconn.MultiResultReader
	reader  *pgconn.ResultReader
	columns []string
}

func (r *postgresBatchRows) Columns() []string { return r.columns }
func (r *postgresBatchRows) ColumnTypeDatabaseTypeName(i int) string {
	oid := r.reader.FieldDescriptions()[i].DataTypeOID
	if dt, ok := r.types.TypeForOID(oid); ok {
		return strings.ToUpper(dt.Name)
	}
	return strconv.FormatUint(uint64(oid), 10)
}
func (r *postgresBatchRows) Close() error {
	_, err := r.reader.Close()
	if drainErr := r.results.Close(); drainErr != nil {
		return drainErr
	}
	return err
}
func (r *postgresBatchRows) Next(dest []driver.Value) error {
	if !r.reader.NextRow() {
		if _, err := r.reader.Close(); err != nil {
			return err
		}
		return io.EOF
	}
	values, fields := r.reader.Values(), r.reader.FieldDescriptions()
	if len(values) != len(dest) || len(values) != len(fields) {
		return errPageRelation
	}
	for i, raw := range values {
		value, err := postgresTextValue(r.types, fields[i].DataTypeOID, raw)
		if err != nil {
			return err
		}
		dest[i] = value
	}
	return nil
}

func postgresTextValue(types *pgtype.Map, oid uint32, raw []byte) (driver.Value, error) {
	if raw == nil {
		return nil, nil
	}
	switch oid {
	case pgtype.BoolOID, pgtype.ByteaOID, pgtype.CIDOID, pgtype.OIDOID, pgtype.XIDOID,
		pgtype.DateOID, pgtype.Float4OID, pgtype.Float8OID, pgtype.Int2OID, pgtype.Int4OID,
		pgtype.Int8OID, pgtype.JSONOID, pgtype.JSONBOID, pgtype.TimestampOID, pgtype.TimestamptzOID, pgtype.XMLOID:
		dt, ok := types.TypeForOID(oid)
		if !ok {
			return nil, errPageRelation
		}
		return dt.Codec.DecodeDatabaseSQLValue(types, oid, pgtype.TextFormatCode, raw)
	default:
		return string(raw), nil
	}
}
