package sqlservice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jumpserver/koko/pkg/chen/dialect"
	gooraerr "github.com/sijms/go-ora/v2/network"
)

// OracleCurrentSchemaSQL reads the effective schema of the current physical session.
const OracleCurrentSchemaSQL = "SELECT SYS_CONTEXT('USERENV','CURRENT_SCHEMA') FROM DUAL"

func oracleApplicationOwner(d dialect.ID, owner string) string {
	if d == dialect.Oracle {
		// Oracle 12c+ explicitly marks maintained accounts. Avoid fragile APEX
		// version-name lists, and do not assume this column exists in DM/OB.
		return " AND " + owner + " IN (SELECT USERNAME FROM ALL_USERS WHERE ORACLE_MAINTAINED = 'N')"
	}
	return ""
}

// Oracle before 12c has no ORACLE_MAINTAINED flag. A retry removes only that
// optional edit classification filter. ALL_* authorization, the edit path's
// explicit system-owner guard, caller scope and bind arguments stay unchanged.
func queryCatalogRows(ctx context.Context, conn *sql.Conn, d dialect.ID, query string, args ...any) (*sql.Rows, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err == nil || d != dialect.Oracle || !strings.Contains(query, "ORACLE_MAINTAINED") {
		return rows, err
	}
	var oracle *gooraerr.OracleError
	if !errors.As(err, &oracle) || oracle.ErrCode != 904 {
		return nil, err
	}
	fallback := query
	for _, owner := range []string{"o.OWNER", "f.OWNER", "schemaname"} {
		fallback = strings.ReplaceAll(fallback, oracleApplicationOwner(dialect.Oracle, owner), "")
	}
	if fallback == query {
		return nil, err
	}
	return conn.QueryContext(ctx, fallback, args...)
}

// DBA_* is optional: SELECT on a business table does not grant segment metadata.
// A failed optional privilege probe never triggers a privilege change.
func overviewOracleSegmentAccess(ctx context.Context, conn *sql.Conn) (bool, error) {
	rows, err := conn.QueryContext(ctx, "SELECT BYTES FROM DBA_SEGMENTS WHERE 1=0")
	if err != nil {
		var oracle *gooraerr.OracleError
		if errors.As(err, &oracle) && (oracle.ErrCode == 942 || oracle.ErrCode == 1031) {
			return false, nil
		}
		return false, err
	}
	return true, rows.Close()
}

func overviewOracleSegmentJoin(broad bool) string {
	segments, indexes, lobs, owner := "USER_SEGMENTS", "USER_INDEXES", "USER_LOBS", "USER"
	if broad {
		segments, indexes, lobs, owner = "DBA_SEGMENTS", "ALL_INDEXES", "ALL_LOBS", "s.OWNER"
	}
	tableRows := `SELECT ` + owner + ` AS owner,s.SEGMENT_NAME AS table_name,s.BYTES,'data' AS category FROM ` + segments + ` s WHERE s.SEGMENT_TYPE IN ('TABLE','TABLE PARTITION','TABLE SUBPARTITION')`
	indexOwner, indexJoin := "i.TABLE_OWNER", ""
	lobOwner, lobJoin := "USER", ""
	if broad {
		indexJoin = " AND i.OWNER=s.OWNER"
		lobOwner = "l.OWNER"
		lobJoin = " AND l.OWNER=s.OWNER"
	}
	return ` LEFT JOIN (SELECT owner,table_name,SUM(CASE WHEN category='data' THEN bytes ELSE 0 END) AS data_bytes,SUM(CASE WHEN category='index' THEN bytes ELSE 0 END) AS index_bytes,SUM(bytes) AS total_bytes FROM (` + tableRows + `
 UNION ALL SELECT ` + indexOwner + `,i.TABLE_NAME,s.BYTES,'index' FROM ` + segments + ` s JOIN ` + indexes + ` i ON i.INDEX_NAME=s.SEGMENT_NAME` + indexJoin + ` WHERE s.SEGMENT_TYPE IN ('INDEX','INDEX PARTITION','INDEX SUBPARTITION')
 UNION ALL SELECT ` + lobOwner + `,l.TABLE_NAME,s.BYTES,CASE WHEN s.SEGMENT_NAME=l.INDEX_NAME THEN 'index' ELSE 'data' END FROM ` + segments + ` s JOIN ` + lobs + ` l ON s.SEGMENT_NAME IN (l.SEGMENT_NAME,l.INDEX_NAME)` + lobJoin + `
 ) segments GROUP BY owner,table_name) z ON z.owner=o.schemaname AND z.table_name=o.objectname`
}

const oracleBrowseColumnsSQL = `SELECT o.kind, c.OWNER, c.TABLE_NAME, c.COLUMN_ID, c.COLUMN_NAME, c.DATA_TYPE,
CASE WHEN c.NULLABLE = 'Y' THEN 1 ELSE 0 END,
c.DATA_LENGTH, c.DATA_PRECISION, c.DATA_SCALE, c.CHAR_LENGTH, c.CHAR_USED
FROM (
 SELECT OWNER, TABLE_NAME, 'TABLE' AS kind FROM SYS.ALL_TABLES WHERE OWNER=:1 AND TABLE_NAME=:2
 UNION ALL
 SELECT OWNER, VIEW_NAME, 'VIEW' FROM SYS.ALL_VIEWS WHERE OWNER=:3 AND VIEW_NAME=:4
) o JOIN SYS.ALL_TAB_COLUMNS c ON c.OWNER=o.OWNER AND c.TABLE_NAME=o.TABLE_NAME
WHERE c.COLUMN_ID > 0`

// Read kind and columns from the same dictionary snapshot. Neither table nor
// column comments participate in browsing. Keep optional key discovery separate:
// loss of index visibility must not invalidate an otherwise readable relation.
func oracleBrowseColumns(ctx context.Context, conn *sql.Conn, table *EditTable) error {
	query := catalogQuery{
		SQL:  oracleBrowseColumnsSQL + " ORDER BY c.COLUMN_ID",
		Args: []any{table.Schema, table.Table, table.Schema, table.Table},
	}
	rows, err := conn.QueryContext(ctx, query.SQL, query.Args...)
	if err != nil {
		return fmt.Errorf("read Oracle browse columns: %w", err)
	}
	defer rows.Close()
	seen := make(map[string]bool)
	var last int
	for rows.Next() {
		var kind, owner, name string
		var ordinal int
		var col EditColumn
		var length, precision, scale, charLength sql.NullInt64
		var units sql.NullString
		if err := rows.Scan(&kind, &owner, &name, &ordinal, &col.Name, &col.DataType,
			&col.Nullable, &length, &precision, &scale, &charLength, &units); err != nil {
			return err
		}
		if owner != table.Schema || name != table.Table || (kind != "TABLE" && kind != "VIEW") ||
			(last > 0 && table.View != (kind == "VIEW")) || ordinal <= last || col.Name == "" || seen[col.Name] {
			return fmt.Errorf("inconsistent Oracle browse metadata")
		}
		last, seen[col.Name] = ordinal, true
		table.View = kind == "VIEW"
		col.DataType = catalogColumnType(dialect.Oracle, col.DataType, length, precision, scale, charLength, units)
		col.Supported = EditTypeSupported(dialect.Oracle, col.DataType)
		table.Columns = append(table.Columns, col)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(table.Columns) == 0 {
		return ErrCatalogNotFound
	}
	return ctx.Err()
}
