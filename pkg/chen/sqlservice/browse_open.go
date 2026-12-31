package sqlservice

import (
	"context"
	"database/sql"
	"errors"

	"github.com/go-sql-driver/mysql"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	gooraerr "github.com/sijms/go-ora/v2/network"
)

// BrowseSnapshot describes a catalog lookup on the pinned connection. A nil
// Settings requires the normal live context path before planning a replay.
type BrowseSnapshot struct {
	EditTable
	Settings []string
}

// OpenBrowseTable combines the columns, unique keys and current session facts
// for a qualified table. The worker still checks the context after admission.
func OpenBrowseTable(ctx context.Context, conn *sql.Conn, d dialect.ID, scope Context, schema, table string) (BrowseSnapshot, error) {
	loadSeparately := func() (BrowseSnapshot, error) {
		t, err := LoadBrowseTable(ctx, conn, d, scope, schema, table)
		return BrowseSnapshot{EditTable: t}, err
	}
	if schema == "" || table == "" || (d != dialect.MySQL && d != dialect.PostgreSQL && d != dialect.Oracle) {
		return loadSeparately()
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
	q, args := openBrowseSQL(d, out.EditTable)
	rows, err := conn.QueryContext(ctx, q, args...)
	if err != nil {
		// A restricted optional catalog may require separate visibility and
		// column lookups. Never reinterpret a scan or close failure as a miss.
		if ctx.Err() == nil && optionalKeyAccessError(err) {
			return loadSeparately()
		}
		return BrowseSnapshot{}, err
	}
	scanErr := scanBrowseMetadata(rows, d, &out)
	closeErr := rows.Close()
	if err := errors.Join(scanErr, closeErr, ctx.Err()); err != nil {
		return BrowseSnapshot{}, err
	}
	if len(out.Columns) == 0 {
		// Resolve case and visibility through the ordinary catalog rules.
		return loadSeparately()
	}
	if d == dialect.Oracle && !out.View {
		// Keep the optional key lookup independent of the column cursor.
		out.PrimaryKey, err = browseUniqueKey(ctx, conn, d, out.EditTable)
		if err != nil && !optionalKeyAccessError(err) {
			return BrowseSnapshot{}, err
		}
	}
	return out, ctx.Err()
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
		return mysqlBrowseSQL(s, t)
	case dialect.Oracle:
		return `WITH cols(kind_,owner_,tbl,pos,col,typ,nullable_,len_,prec_,scale_,chars_,units_) AS (` + oracleBrowseColumnsSQL + `)
SELECT 0,col,pos,NULL,NULL,CASE WHEN kind_='VIEW' THEN 1 ELSE 0 END,typ,nullable_,
owner_,tbl,len_,prec_,scale_,chars_,units_ FROM cols
UNION ALL SELECT -2, SYS_CONTEXT('USERENV','DB_NAME'), 0, SYS_CONTEXT('USERENV','CURRENT_SCHEMA'),
 NULL, NULL, SYS_CONTEXT('USERENV','CURRENT_USER'), NULL, SYS_CONTEXT('USERENV','SESSION_USER'),
 SESSIONTIMEZONE, NULL, NULL, NULL, NULL, DBTIMEZONE FROM SYS.DUAL
UNION ALL SELECT -1, VALUE, 0, PARAMETER, NULL, NULL, NULL, NULL, NULL, NULL,
 NULL, NULL, NULL, NULL, NULL FROM SYS.NLS_SESSION_PARAMETERS
ORDER BY 1,4,3`, []any{s, t, s, t}
	}
	return "", nil
}

func mysqlBrowseSQL(schema, table string) (string, []any) {
	target, args := mysqlCatalogTarget(schema, table)
	keys, bind := browseUniqueKeySQL(dialect.MySQL, schema, table)
	return `SELECT 0 AS section, c.COLUMN_NAME, c.ORDINAL_POSITION AS pos, NULL AS idx,
NULL, t.TABLE_TYPE<>'BASE TABLE', c.COLUMN_TYPE, c.IS_NULLABLE='YES'` +
		mysqlVisibleColumnsFrom(target, true) + `
UNION ALL SELECT 1,k.COLUMN_NAME,k.SEQ_IN_INDEX,k.INDEX_NAME,k.key_size,NULL,NULL,NULL
FROM (` + keys + `) AS k ORDER BY section,BINARY idx,pos`, append(args, bind...)
}

func scanBrowseMetadata(rows *sql.Rows, d dialect.ID, snapshot *BrowseSnapshot) error {
	table := &snapshot.EditTable
	var settings []string
	valid := true
	var part, ordinal, last, keyRows int
	var name, index, typ, owner, object, units sql.NullString
	var total sql.NullInt64
	var view, nullable sql.NullBool
	var length, precision, scale, chars sql.NullInt64
	dest := []any{&part, &name, &ordinal, &index, &total, &view, &typ, &nullable}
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
				valid = name.Valid && index.Valid && typ.Valid && owner.Valid && object.Valid && units.Valid
				settings = []string{name.String, index.String, typ.String, owner.String, object.String, units.String}
			case d == dialect.Oracle && part == -1 && len(settings) >= 6 && len(settings) < 6+2*1024:
				valid = valid && name.Valid && index.String != "" && (len(settings) == 6 || settings[len(settings)-2] != index.String)
				settings = append(settings, index.String, name.String)
			default:
				return errors.New("invalid browse context")
			}
			continue
		}
		if part == 1 && d != dialect.Oracle {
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
			typ.String = catalogColumnType(d, typ.String, length, precision, scale, chars, units)
		}
		table.Columns = append(table.Columns, EditColumn{Name: name.String, DataType: typ.String, Nullable: nullable.Bool, Supported: EditTypeSupported(d, typ.String)})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if valid && (d == dialect.PostgreSQL && len(settings) == 7 && settings[0] == table.Database && settings[3] == "on" ||
		d == dialect.Oracle && len(settings) > 6) {
		snapshot.Settings = settings
	}
	if !table.View && keyRows > 0 && keyRows <= 4096 {
		table.PrimaryKey = keys.best()
	}
	return nil
}
