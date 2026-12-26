package sqlservice

import (
	"context"
	"database/sql"

	"github.com/jumpserver/koko/pkg/chen/dialect"
)

type oracleBrowseRead struct {
	schema   string
	withKeys bool
	fresh    bool // SET has completed, but CURRENT_SCHEMA is not yet confirmed
}

// ReopenOracleBrowseTable uses only the current operation's dictionary.
// A returned reader's settings are a comparison target, never a cache.
func ReopenOracleBrowseTable(ctx context.Context, conn *sql.Conn, scope Context, table string) (BrowseSnapshot, error) {
	if scope.Database == "" || scope.Schema == "" || table == "" {
		return BrowseSnapshot{}, ErrCatalogForbidden
	}
	return openBrowseTable(ctx, conn, dialect.Oracle, scope, scope.Schema, table, oracleBrowseRead{schema: scope.Schema, withKeys: true})
}

// Keep the existing physical column, identity and ordering projections.
// For a combined read the spare text fields on each NLS row carry the
// next pair without delimiters, casts, truncation or an extra join.
func oracleBrowseSQL(table EditTable, withKeys bool) (string, []any) {
	s, t := table.Schema, table.Table
	args := []any{s, t, s, t}
	const cols = `WITH cols(kind_,owner_,tbl,pos,col,typ,nullable_,len_,prec_,scale_,chars_,units_) AS (` + oracleBrowseColumnsSQL + `)`
	const facts = `
SELECT 0,col,pos,NULL,NULL,CASE WHEN kind_='VIEW' THEN 1 ELSE 0 END,typ,nullable_,
owner_,tbl,len_,prec_,scale_,chars_,units_ FROM cols
UNION ALL SELECT -2, SYS_CONTEXT('USERENV','DB_NAME'), 0, SYS_CONTEXT('USERENV','CURRENT_SCHEMA'),
 NULL, NULL, SYS_CONTEXT('USERENV','CURRENT_USER'), NULL, SYS_CONTEXT('USERENV','SESSION_USER'),
 SESSIONTIMEZONE, NULL, NULL, NULL, NULL, DBTIMEZONE FROM SYS.DUAL
`
	const order = "ORDER BY 1,4,3"
	if !withKeys {
		return cols + facts + `UNION ALL SELECT -1, VALUE, 0, PARAMETER, NULL, NULL, NULL, NULL, NULL, NULL,
 NULL, NULL, NULL, NULL, NULL FROM SYS.NLS_SESSION_PARAMETERS
` + order, args
	}
	keys, args := browseUniqueKeyQuery(dialect.Oracle, s, t, args)
	return cols + `,
keys_(idx_,col_,seq_,parts_) AS (` + keys + `),
nls_ AS (
 SELECT PARAMETER, VALUE, ROW_NUMBER() OVER (ORDER BY PARAMETER) pos_, COUNT(*) OVER () total_,
 LEAD(PARAMETER) OVER (ORDER BY PARAMETER) next_name_, LEAD(VALUE) OVER (ORDER BY PARAMETER) next_value_
 FROM SYS.NLS_SESSION_PARAMETERS)` + facts + `UNION ALL SELECT -1,VALUE,pos_,PARAMETER,total_,NULL,next_value_,NULL,next_name_,NULL,NULL,NULL,NULL,NULL,NULL
FROM nls_ WHERE MOD(pos_,2)=1
UNION ALL SELECT 1,col_,seq_,idx_,parts_,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL
FROM keys_ WHERE ROWNUM<=4097 AND EXISTS (SELECT 1 FROM cols WHERE kind_='TABLE')
` + order, args
}

// Count and ordinal validate both halves, including the last odd item.
// Preserve the worker's exact order and original 1024-setting limit.
type oracleNLSPairs struct {
	count int
	seen  map[string]bool
}

func (p *oracleNLSPairs) append(settings *[]string, pos int, total sql.NullInt64, name, value, nextName, nextValue sql.NullString) bool {
	if !total.Valid || total.Int64 < 1 || total.Int64 > 1024 || len(*settings) < 6 || pos != (len(*settings)-6)/2+1 || pos > int(total.Int64) {
		return false
	}
	if p.seen == nil {
		p.count = int(total.Int64)
		p.seen = make(map[string]bool, p.count)
	}
	if p.count != int(total.Int64) || !name.Valid || name.String == "" || !value.Valid || p.seen[name.String] {
		return false
	}
	p.seen[name.String] = true
	*settings = append(*settings, name.String, value.String)
	if pos == p.count {
		return !nextName.Valid && !nextValue.Valid
	}
	if !nextName.Valid || nextName.String == "" || !nextValue.Valid || p.seen[nextName.String] {
		return false
	}
	p.seen[nextName.String] = true
	*settings = append(*settings, nextName.String, nextValue.String)
	return true
}
