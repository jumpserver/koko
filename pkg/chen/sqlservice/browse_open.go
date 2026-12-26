package sqlservice

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	gooraerr "github.com/sijms/go-ora/v2/network"
)

// BrowseSnapshot describes a catalog lookup on the pinned connection. A nil
// Settings requires the normal live context path before planning a replay.
type BrowseSnapshot struct {
	EditTable
	Settings         []string
	NarrowOraclePage bool // current projection only, never valid for replay
}

// OpenBrowseTable combines the columns, unique keys and current session facts
// for a qualified table. The worker still checks the context after admission.
func OpenBrowseTable(ctx context.Context, conn *sql.Conn, d dialect.ID, scope Context, schema, table string) (BrowseSnapshot, error) {
	return openBrowseTable(ctx, conn, d, scope, schema, table, oracleBrowseRead{})
}

// OpenOracleBrowseLease confirms a newly selected schema with the same
// qualified catalog read that describes the requested table. No unqualified
// key or fallback lookup may run before the live schema has been checked.
// A nil snapshot leaves the regular catalog read in its original timeout.
func OpenOracleBrowseLease(ctx context.Context, conn *sql.Conn, scope Context, table string, withKeys bool) (*BrowseSnapshot, error) {
	if scope.Database == "" || scope.Schema == "" || table == "" {
		return nil, ErrCatalogForbidden
	}
	if end, ok := ctx.Deadline(); ok && time.Until(end) < catalogTimeout {
		// A slow login must not consume the following metadata budget.
		return nil, confirmOracleSchema(ctx, conn, scope.Schema)
	}
	out, err := openBrowseTable(ctx, conn, dialect.Oracle, scope, scope.Schema, table, oracleBrowseRead{schema: scope.Schema, withKeys: withKeys, fresh: true})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func confirmOracleSchema(ctx context.Context, conn *sql.Conn, expected string) error {
	var actual string
	if err := conn.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV','CURRENT_SCHEMA') FROM SYS.DUAL").Scan(&actual); err != nil {
		return err
	}
	if actual != expected {
		return ErrCatalogForbidden
	}
	return ctx.Err()
}

func openBrowseTable(ctx context.Context, conn *sql.Conn, d dialect.ID, scope Context, schema, table string, oracle oracleBrowseRead) (BrowseSnapshot, error) {
	legacy := func() (BrowseSnapshot, error) {
		t, err := LoadBrowseTable(ctx, conn, d, scope, schema, table)
		return BrowseSnapshot{EditTable: t}, err
	}
	if schema == "" || table == "" || (d != dialect.MySQL && d != dialect.PostgreSQL && d != dialect.Oracle) {
		return legacy()
	}
	out := BrowseSnapshot{EditTable: EditTable{Database: scope.Database, Schema: schema, Table: table}}
	if d == dialect.MySQL {
		out.Database = schema
	}
	if err := validateCatalogInput(conn, d, out.Database, schema, table); err != nil {
		return out, err
	}
	var cancel context.CancelFunc
	ctx, cancel = MetadataContext(ctx, d)
	defer cancel()
	if d == dialect.Oracle {
		if err := catalogDatabaseAccess(ctx, conn, d, out.Database); err != nil {
			return out, err
		}
	}
	var q string
	var args []any
	if oracle.withKeys {
		q, args = oracleBrowseSQL(out.EditTable, true)
	} else {
		q, args = openBrowseSQL(d, out.EditTable)
	}
	rows, err := conn.QueryContext(ctx, q, args...)
	if oracle.withKeys && err != nil && optionalKeyAccessError(err) && ctx.Err() == nil {
		// Only a restricted optional dictionary can fall back before
		// scanning. Keep the original deadline and visibility checks.
		// A fresh lease still needs a trusted schema header or the
		// original explicit proof. Never retry after a row or Close error.
		oracle.withKeys = false
		return openBrowseTable(ctx, conn, d, scope, schema, table, oracle)
	}
	if err == nil {
		err = scanBrowseMetadataForSchema(rows, d, &out, oracle)
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if oracle.schema != "" && err != nil {
			// Never recover a partial scan or uncertain close as a catalog miss.
			return BrowseSnapshot{}, err
		}
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if err != nil && !optionalKeyAccessError(err) {
		return out, err
	}
	if oracle.fresh {
		// Without a complete header require the original separate proof.
		if len(out.Settings) == 0 {
			if err := confirmOracleSchema(ctx, conn, oracle.schema); err != nil {
				return BrowseSnapshot{}, err
			}
		}
		if err != nil || len(out.Columns) == 0 {
			// resolveBrowse runs the regular visibility and case resolution.
			return BrowseSnapshot{}, ctx.Err()
		}
	}
	if err == nil && len(out.Columns) > 0 {
		// A separate key lookup avoids an expensive Oracle dictionary
		// plan. Close the column cursor first. Keep the ordinary rules
		// for views, optional keys, and complete non-null ordering.
		if d == dialect.Oracle && !out.View && !oracle.withKeys {
			out.PrimaryKey, err = browseUniqueKey(ctx, conn, d, out.EditTable)
			if err != nil && !optionalKeyAccessError(err) {
				return out, err
			}
		}
		return out, ctx.Err()
	}
	// Missing exact case or a restricted optional directory. Use the normal
	// visibility and resolution checks before any business SQL is submitted.
	return legacy()
}

func optionalKeyAccessError(err error) bool {
	var ora *gooraerr.OracleError
	var my *mysql.MySQLError
	var pg interface{ SQLState() string }
	return errors.As(err, &ora) && (ora.ErrCode == 942 || ora.ErrCode == 1031 || ora.ErrCode == 904) ||
		errors.As(err, &my) && (my.Number == 1142 || my.Number == 1143 || my.Number == 1054) ||
		errors.As(err, &pg) && (pg.SQLState() == "42501" || pg.SQLState() == "42703" || pg.SQLState() == "42883")
}

// Each column appears once, followed by each complete index component once.
// Joining these two lists would multiply rows for multi-column or shared keys.
// Keep the same exact names, visibility checks and optional key restrictions
// as the individual readers. No name is spliced into a SQL identifier.
func openBrowseSQL(d dialect.ID, table EditTable) (string, []any) {
	s, t := table.Schema, table.Table
	switch d {
	case dialect.PostgreSQL:
		keys, args := browseUniqueKeyQuery(d, s, t, []any{table.Database, s, t})
		return `WITH cols(is_view,col,typ,nullable,pos) AS (` + postgresBrowseColumnsSQL + `),
keys_(idx,col,pos,parts) AS (` + keys + `)
SELECT 0, col, pos, NULL, NULL, is_view, typ, nullable FROM cols
UNION ALL SELECT 1, col, pos, idx, parts, NULL, NULL, NULL FROM keys_
UNION ALL SELECT -1, value_, pos, NULL, NULL, NULL, NULL, NULL FROM (VALUES
 (1,pg_catalog.current_database()::pg_catalog.text),
 (2,pg_catalog.current_schema()::pg_catalog.text),
 (3,pg_catalog.current_setting('search_path')),
 (4,pg_catalog.current_setting('standard_conforming_strings')),
 (5,current_user::pg_catalog.text),
 (6,pg_catalog.current_setting('TimeZone')),
 (7,pg_catalog.current_setting('row_security'))) AS settings_(pos,value_)
ORDER BY 1,4,3`, args
	case dialect.MySQL:
		return mysqlBrowseSQL(s, t, false)
	case dialect.Oracle:
		return oracleBrowseSQL(table, false)
	}
	return "", nil
}

func mysqlBrowseSQL(schema, table string, session bool) (string, []any) {
	target, args := mysqlCatalogTarget(schema, table)
	keys, bind := browseUniqueKeySQL(dialect.MySQL, schema, table)
	var prefix, header string
	if session {
		// Dedicated fields avoid coercing column and key names or their
		// collations into the types of SQL mode, identity and connection ID.
		prefix = "NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,"
		header = "\nUNION ALL SELECT " + MySQLSessionFields + ",-1,NULL,NULL,NULL,NULL,NULL,NULL,NULL"
	}
	return "SELECT " + prefix + `0 AS section, c.COLUMN_NAME, c.ORDINAL_POSITION AS pos, NULL AS idx,
NULL, t.TABLE_TYPE<>'BASE TABLE', c.COLUMN_TYPE, c.IS_NULLABLE='YES'` +
		mysqlVisibleColumnsFrom(target, true) + "\nUNION ALL SELECT " + prefix + `1,k.COLUMN_NAME,k.SEQ_IN_INDEX,k.INDEX_NAME,k.key_size,NULL,NULL,NULL
FROM (` + keys + ") AS k" + header + " ORDER BY section,BINARY idx,pos", append(args, bind...)
}

// QueryMySQLBrowse returns one session row (section -1), then the original
// exact-case catalog rows. A nil cursor without error means the optional
// catalog is restricted. The caller must check the connection before fallback.
func QueryMySQLBrowse(ctx context.Context, conn *sql.Conn, scope Context, table string) (*sql.Rows, error) {
	if err := validateCatalogInput(conn, dialect.MySQL, scope.Database, scope.Schema, table); err != nil {
		return nil, err
	}
	query, args := mysqlBrowseSQL(scope.Schema, table, true)
	rows, err := conn.QueryContext(ctx, query, args...)
	if optionalKeyAccessError(err) && ctx.Err() == nil {
		return nil, nil
	}
	return rows, err
}

// ScanMySQLBrowseBody is called only after the session row was verified.
func ScanMySQLBrowseBody(rows *sql.Rows, scope Context, table string) (BrowseSnapshot, error) {
	out := BrowseSnapshot{EditTable: EditTable{Database: scope.Database, Schema: scope.Schema, Table: table}}
	var skip any
	err := scanBrowseMetadata(rows, dialect.MySQL, &out, &skip, &skip, &skip, &skip, &skip, &skip, &skip, &skip)
	return out, err
}

// BrowseRows is the shared scanner input for database/sql and a native
// PostgreSQL batch. The caller still owns the cursor and its final error.
type BrowseRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

// PostgresBrowseRead carries only the current qualified catalog read. It
// does not authorize a statement or make a prior snapshot reusable.
type PostgresBrowseRead struct {
	SQL      string
	Args     []any
	Snapshot BrowseSnapshot
}

func PreparePostgresBrowse(conn *sql.Conn, scope Context, table string) (*PostgresBrowseRead, error) {
	if err := validateCatalogInput(conn, dialect.PostgreSQL, scope.Database, scope.Schema, table); err != nil {
		return nil, err
	}
	out := BrowseSnapshot{EditTable: EditTable{Database: scope.Database, Schema: scope.Schema, Table: table}}
	query, args := openBrowseSQL(dialect.PostgreSQL, out.EditTable)
	return &PostgresBrowseRead{SQL: query, Args: args, Snapshot: out}, nil
}

func (read *PostgresBrowseRead) Scan(rows BrowseRows) error {
	return scanBrowseMetadata(rows, dialect.PostgreSQL, &read.Snapshot)
}

// A limited catalog account may need the existing non-batched visibility
// path. Never recover a failed user statement through this method.
func (read *PostgresBrowseRead) OptionalCatalogError(err error) bool {
	return optionalKeyAccessError(err)
}

func scanBrowseMetadata(rows BrowseRows, d dialect.ID, snapshot *BrowseSnapshot, prefix ...any) error {
	return scanBrowseMetadataForSchema(rows, d, snapshot, oracleBrowseRead{}, prefix...)
}

func scanBrowseMetadataForSchema(rows BrowseRows, d dialect.ID, snapshot *BrowseSnapshot, oracle oracleBrowseRead, prefix ...any) error {
	table := &snapshot.EditTable
	var settings []string
	var pairs oracleNLSPairs
	valid := true
	var part, ordinal, last, keyRows int
	oracleWidth := 24 // []driver.Value header
	var name, index, typ, owner, object, units sql.NullString
	var total sql.NullInt64
	var view, nullable sql.NullBool
	var length, precision, scale, chars sql.NullInt64
	dest := append(prefix, &part, &name, &ordinal, &index, &total, &view, &typ, &nullable)
	if d == dialect.Oracle {
		dest = append(dest, &owner, &object, &length, &precision, &scale, &chars, &units)
	}
	keys := make(browseKeys)
	seen := map[string]bool{}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		if part < 0 {
			if last != 0 || keyRows != 0 {
				return errors.New("out-of-order browse context")
			}
			// The header uses text fields only. The names, order, NULL handling
			// and NLS bound must match the worker's independent fingerprint.
			switch {
			case d == dialect.PostgreSQL && part == -1 && ordinal == len(settings)+1 && ordinal <= 7:
				valid = valid && name.Valid
				settings = append(settings, name.String)
			case d == dialect.Oracle && part == -2 && len(settings) == 0:
				// A later missing NLS setting must not hide a mismatched schema.
				if oracle.schema != "" && index.Valid && index.String != oracle.schema {
					return ErrCatalogForbidden
				}
				valid = name.Valid && index.Valid && typ.Valid && owner.Valid && object.Valid && units.Valid
				settings = []string{name.String, index.String, typ.String, owner.String, object.String, units.String}
			case oracle.withKeys && part == -1:
				if !pairs.append(&settings, ordinal, total, index, name, owner, typ) {
					return errors.New("invalid paired Oracle settings")
				}
			case d == dialect.Oracle && part == -1 && len(settings) >= 6 && len(settings) < 6+2*1024:
				valid = valid && name.Valid && index.String != "" && (len(settings) == 6 || settings[len(settings)-2] != index.String)
				settings = append(settings, index.String, name.String)
			default:
				return errors.New("invalid browse context")
			}
			continue
		}
		if part == 1 && (d != dialect.Oracle || oracle.withKeys) {
			keyRows++
			// Never accept a partial list, even if one index appeared usable.
			if keyRows <= 4096 && !table.View {
				keys.add(d, *table, index.String, name, ordinal, int(total.Int64))
			}
			continue
		}
		if part != 0 || keyRows != 0 || !view.Valid || !nullable.Valid || !typ.Valid || ordinal <= last ||
			name.String == "" || seen[name.String] || last > 0 && view.Bool != table.View ||
			d == dialect.Oracle && (owner.String != table.Schema || object.String != table.Table) {
			return errors.New("inconsistent browse metadata")
		}
		last, seen[name.String], table.View = ordinal, true, view.Bool
		if d == dialect.Oracle {
			oracleWidth = oracleBrowseWidth(oracleWidth, typ.String, length)
			typ.String = catalogColumnType(d, typ.String, length, precision, scale, chars, units)
		}
		table.Columns = append(table.Columns, EditColumn{Name: name.String, DataType: typ.String, Nullable: nullable.Bool, Supported: EditTypeSupported(d, typ.String)})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if oracle.withKeys && (!valid || pairs.count == 0 || len(settings) != 6+2*pairs.count) {
		return errors.New("incomplete Oracle settings")
	}
	if valid && (d == dialect.PostgreSQL && len(settings) == 7 && settings[0] == table.Database && settings[3] == "on" ||
		d == dialect.Oracle && len(settings) > 6) {
		snapshot.Settings = settings
		snapshot.NarrowOraclePage = d == dialect.Oracle && !table.View && len(table.Columns) > 0 &&
			len(table.Columns) <= 32 && oracleWidth > 0
	}
	if !table.View && keyRows > 0 && keyRows <= 4096 {
		table.PrimaryKey = keys.best()
	}
	return nil
}

// Budget at most 2 KiB per row, including conversion to UTF-8, driver
// slots, and per-column framing. Unknown or wide columns opt out for
// the entire projection. This does not change the result byte limit.
func oracleBrowseWidth(width int, native string, length sql.NullInt64) int {
	const maxWidth = 2048
	if width <= 0 || !length.Valid || length.Int64 <= 0 || length.Int64 > maxWidth {
		return 0
	}
	switch native {
	case "CHAR", "VARCHAR2", "NUMBER", "DATE", "TIMESTAMP", "BINARY_FLOAT", "BINARY_DOUBLE":
	default:
		if len(native) != len("TIMESTAMP(6)") || native[:10] != "TIMESTAMP(" ||
			native[10] < '0' || native[10] > '9' || native[11] != ')' {
			return 0
		}
	}
	if width += 32 + 4*int(length.Int64); width > maxWidth {
		return 0
	}
	return width
}
