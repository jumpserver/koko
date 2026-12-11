package sqlservice

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/jumpserver/koko/pkg/chen/dialect"
)

// SHOW GRANTS supports type-specific routine grants even when the account
// cannot read mysql.procs_priv. Ask the server to aggregate its enabled,
// directly granted roles. The server remains authoritative at execution.
func mysqlCanAlterRoutine(ctx context.Context, conn *sql.Conn, ref ObjectRef) bool {
	ctx = CatalogQueryContext(ctx)
	var partial bool
	var roles string
	if err := conn.QueryRowContext(ctx, "SELECT @@global.partial_revokes, CURRENT_ROLE()").Scan(&partial, &roles); err != nil {
		return false
	}
	statement := "SHOW GRANTS FOR CURRENT_USER()"
	if roles != "NONE" {
		rows, err := conn.QueryContext(ctx, `SELECT DISTINCT a.ROLE_NAME,a.ROLE_HOST FROM information_schema.APPLICABLE_ROLES a
 JOIN information_schema.ENABLED_ROLES e ON BINARY a.ROLE_NAME=BINARY e.ROLE_NAME AND BINARY a.ROLE_HOST=BINARY e.ROLE_HOST
 WHERE BINARY CONCAT(a.GRANTEE,'@',a.GRANTEE_HOST)=BINARY CURRENT_USER() ORDER BY a.ROLE_NAME,a.ROLE_HOST`)
		if err != nil {
			return false
		}
		var active []string
		for rows.Next() {
			var user, host string
			if err := rows.Scan(&user, &host); err != nil {
				rows.Close()
				return false
			}
			active = append(active, mysqlObjectIdent(user)+"@"+mysqlObjectIdent(host))
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return false
		}
		if len(active) > 0 {
			statement += " USING " + strings.Join(active, ",")
		}
	}
	rows, err := conn.QueryContext(ctx, statement)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var grant string
		if err := rows.Scan(&grant); err != nil {
			return false
		}
		if mysqlRoutineAlterGrant(grant, ref, partial) {
			return true
		}
	}
	return false
}

// Only exact routine, exact schema and unrestricted global grants are positive
// evidence. A wildcard grant may be shadowed by a more specific schema grant.
func mysqlRoutineAlterGrant(grant string, ref ObjectRef, partial bool) bool {
	tokens := lexMode(grant, dialect.MySQL, true, true)
	if len(tokens) < 6 || !tokens[0].is("GRANT") {
		return false
	}
	on := slices.IndexFunc(tokens, func(t token) bool { return t.is("ON") })
	if on < 3 {
		return false
	}
	allowed := false
	for start := 1; start < on; {
		end := start
		for end < on && tokens[end].kind != ',' {
			end++
		}
		if end-start == 2 && ((tokens[start].is("ALTER") && tokens[start+1].is("ROUTINE")) || (tokens[start].is("ALL") && tokens[start+1].is("PRIVILEGES"))) {
			allowed = true
			break
		}
		start = end + 1
	}
	if !allowed {
		return false
	}
	t := tokens[on+1:]
	if len(t) < 4 {
		return false
	}
	if t[0].is(string(ref.Kind)) {
		return len(t) >= 5 && t[1].ident() && t[1].value == ref.Schema && t[2].kind == '.' && t[3].ident() && t[3].value == ref.Name && t[4].is("TO")
	}
	if t[1].kind != '.' || t[2].kind != '*' || !t[3].is("TO") {
		return false
	}
	if t[0].kind == '*' {
		return !partial
	}
	return t[0].ident() && t[0].value == ref.Schema
}
