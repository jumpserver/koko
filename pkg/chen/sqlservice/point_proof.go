package sqlservice

import (
	"encoding/hex"
	"strings"

	"github.com/pingcap/tidb/pkg/parser/mysql"
)

// MySQLPointSyntaxMode is the same parser default used by AnalyzeForExecution.
// Making it explicit retains the AST for a mode-independent token stream.
// It is never used as the live connection fingerprint.
const MySQLPointSyntaxMode = mysql.DefaultSQLMode

// MySQLPointEvidence reuses the same visible base-table and case rules as
// MySQLStarSessionRows. The caller has already rejected non-ASCII names,
// aliases and duplicates and will verify the actual result labels as well.
func MySQLPointEvidence(source EditableSource) string {
	target, args := mysqlCatalogTarget(source.Schema, source.Table)
	if len(args) != 0 || len(source.Columns) == 0 {
		return ""
	}
	if source.Schema == "" {
		target = "(SELECT DATABASE() AS db, tbl FROM " + target + ") AS target"
	}
	names := make([]string, len(source.Columns))
	for i, col := range source.Columns {
		names[i] = "_ascii X'" + hex.EncodeToString([]byte(col.Name)) + "'"
	}
	// Keep the catalog's exact byte comparisons. Unary BINARY would add
	// diagnostics to the user-visible statement on recent MySQL versions.
	count := "(SELECT COUNT(*)" + mysqlVisibleColumnsBase(target, false) + `
AND CAST(t.TABLE_SCHEMA AS BINARY)=CAST(target.db AS BINARY) AND CAST(t.TABLE_NAME AS BINARY)=CAST(target.tbl AS BINARY)
AND CAST(c.TABLE_SCHEMA AS BINARY)=CAST(t.TABLE_SCHEMA AS BINARY) AND CAST(c.TABLE_NAME AS BINARY)=CAST(t.TABLE_NAME AS BINARY)
AND CAST(s.SCHEMA_NAME AS BINARY)=CAST(t.TABLE_SCHEMA AS BINARY) AND t.ENGINE` + mysqlPageEngines +
		" AND CAST(c.COLUMN_NAME AS BINARY) IN (" + strings.Join(names, ",") + "))"
	return "JSON_ARRAY(" + MySQLSessionFields + ", " + count + ")"
}
