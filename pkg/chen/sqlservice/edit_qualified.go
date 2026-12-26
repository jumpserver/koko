package sqlservice

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jumpserver/koko/pkg/chen/dialect"
)

// The table is already qualified. Read the base object, visible columns,
// flags and primary key in one statement on the owning connection. A visible
// subset of a composite key must never become a single-column row identity.
const postgresEditTableSQL = `SELECT c.oid::text, CURRENT_USER, a.attnum, a.attname,
pg_catalog.format_type(a.atttypid,a.atttypmod), NOT (a.attnotnull OR t.typnotnull),
COALESCE(pg_catalog.to_jsonb(a)->>'attgenerated','')<>'',
COALESCE(pg_catalog.to_jsonb(a)->>'attidentity','')<>'', ad.oid IS NOT NULL,
COALESCE(pg_catalog.array_position(k.conkey,a.attnum),0), COALESCE(pg_catalog.array_length(k.conkey,1),0)
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
JOIN pg_catalog.pg_attribute a ON a.attrelid=c.oid
JOIN pg_catalog.pg_type t ON t.oid=a.atttypid
LEFT JOIN pg_catalog.pg_attrdef ad ON ad.adrelid=c.oid AND ad.adnum=a.attnum
LEFT JOIN pg_catalog.pg_constraint k ON k.conrelid=c.oid AND k.contype='p'
WHERE pg_catalog.current_database()=$1 AND n.nspname=$2 AND c.relname=$3 AND c.relkind IN ('r','p')
AND n.nspname IN (SELECT schema_name FROM information_schema.schemata)
AND pg_catalog.has_schema_privilege(n.oid,'USAGE')
AND pg_catalog.has_any_column_privilege(c.oid,'SELECT,INSERT,UPDATE,REFERENCES')
AND a.attnum>0 AND NOT a.attisdropped
AND pg_catalog.has_column_privilege(c.oid,a.attnum,'SELECT,INSERT,UPDATE,REFERENCES')
ORDER BY a.attnum`

// Keep ALL_TAB_COLUMNS as the visibility boundary. Missing flags in
// ALL_TAB_COLS are unknown, never evidence that a column is writable.
const oracleEditTableSQL = `WITH target AS (SELECT :1 owner_name, :2 relation_name FROM DUAL),
pk AS (SELECT k.COLUMN_NAME, k.POSITION
 FROM target x JOIN ALL_CONSTRAINTS p ON p.OWNER=x.owner_name AND p.TABLE_NAME=x.relation_name
 JOIN ALL_CONS_COLUMNS k ON k.OWNER=p.OWNER AND k.TABLE_NAME=p.TABLE_NAME AND k.CONSTRAINT_NAME=p.CONSTRAINT_NAME
 WHERE p.CONSTRAINT_TYPE='P' AND p.STATUS='ENABLED' AND p.VALIDATED='VALIDATED')
SELECT TO_CHAR(o.OBJECT_ID), SYS_CONTEXT('USERENV','CURRENT_USER'), c.COLUMN_ID, c.COLUMN_NAME, c.DATA_TYPE,
CASE c.NULLABLE WHEN 'Y' THEN 1 WHEN 'N' THEN 0 END,
CASE f.VIRTUAL_COLUMN WHEN 'YES' THEN 1 WHEN 'NO' THEN 0 END,
CASE f.IDENTITY_COLUMN WHEN 'YES' THEN 1 WHEN 'NO' THEN 0 END,
CASE WHEN f.DEFAULT_LENGTH>0 THEN 1 ELSE 0 END,
NVL(pk.POSITION,0), (SELECT COUNT(*) FROM pk),
c.DATA_LENGTH,c.DATA_PRECISION,c.DATA_SCALE,c.CHAR_LENGTH,c.CHAR_USED
FROM target x JOIN ALL_TABLES t ON t.OWNER=x.owner_name AND t.TABLE_NAME=x.relation_name
JOIN ALL_OBJECTS o ON o.OWNER=t.OWNER AND o.OBJECT_NAME=t.TABLE_NAME AND o.OBJECT_TYPE='TABLE'
JOIN ALL_TAB_COLUMNS c ON c.OWNER=t.OWNER AND c.TABLE_NAME=t.TABLE_NAME
LEFT JOIN ALL_TAB_COLS f ON f.OWNER=c.OWNER AND f.TABLE_NAME=c.TABLE_NAME AND f.COLUMN_NAME=c.COLUMN_NAME AND f.HIDDEN_COLUMN='NO'
LEFT JOIN pk ON pk.COLUMN_NAME=c.COLUMN_NAME
WHERE c.COLUMN_ID>0 ORDER BY c.COLUMN_ID`

func loadQualifiedEditTable(ctx context.Context, conn *sql.Conn, d dialect.ID, out EditTable) (EditTable, error) {
	var rows *sql.Rows
	var err error
	switch d {
	case dialect.PostgreSQL:
		rows, err = conn.QueryContext(ctx, postgresEditTableSQL, out.Database, out.Schema, out.Table)
	case dialect.Oracle:
		rows, err = conn.QueryContext(ctx, oracleEditTableSQL, out.Schema, out.Table)
	default:
		return out, ErrUnsupportedDialect
	}
	if err != nil {
		return out, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	keys := map[int]string{}
	var last, size int
	for rows.Next() {
		var col EditColumn
		var id, principal string
		var ordinal, pos, total int
		var generated, identity sql.NullBool
		var length, precision, scale, charLength sql.NullInt64
		var units sql.NullString
		dest := []any{&id, &principal, &ordinal, &col.Name, &col.DataType, &col.Nullable,
			&generated, &identity, &col.HasDefault, &pos, &total}
		if d == dialect.Oracle {
			dest = append(dest, &length, &precision, &scale, &charLength, &units)
		}
		if err = rows.Scan(dest...); err != nil {
			return out, err
		}
		if id == "" || principal == "" || ordinal <= last || col.Name == "" || seen[col.Name] ||
			last != 0 && (id != out.ObjectID || principal != out.Principal || size != total) ||
			pos < 0 || pos > total || keys[pos] != "" {
			return out, fmt.Errorf("%w: ambiguous column or key metadata", ErrNotEditable)
		}
		if !generated.Valid || !identity.Valid {
			return out, ErrEditColumnFlagsUnknown
		}
		if d == dialect.Oracle {
			col.DataType = catalogColumnType(d, col.DataType, length, precision, scale, charLength, units)
		}
		out.ObjectID, out.Principal = id, principal
		last, size, seen[col.Name] = ordinal, total, true
		col.Supported = EditTypeSupported(d, col.DataType)
		col.Generated, col.Identity = generated.Bool, identity.Bool
		if pos > 0 {
			keys[pos], col.PrimaryKey = col.Name, true
		}
		out.Columns = append(out.Columns, col)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if last == 0 || len(keys) != size {
		return out, fmt.Errorf("%w: incomplete column or key metadata", ErrNotEditable)
	}
	for i := 1; i <= size; i++ {
		out.PrimaryKey = append(out.PrimaryKey, keys[i])
	}
	out.Transactional = true
	return out, ctx.Err()
}
