package engine

import (
	"context"
	"database/sql"
	"errors"
)

// ALL_TAB_COLS includes hidden columns. Do not use the projection's
// ALL_TAB_COLUMNS to check for virtual or user-defined column types.
const oraclePageGuard = `CASE WHEN
 EXISTS (SELECT 1 FROM SYS.ALL_TABLES WHERE OWNER=:1 AND TABLE_NAME=:2)
 AND NOT EXISTS (SELECT 1 FROM SYS.ALL_TAB_COLS WHERE OWNER=:3 AND TABLE_NAME=:4
                 AND (VIRTUAL_COLUMN IS NULL OR VIRTUAL_COLUMN<>'NO' OR DATA_TYPE_OWNER IS NOT NULL))
 AND NOT EXISTS (SELECT 1 FROM SYS.ALL_POLICIES WHERE OBJECT_OWNER=:5 AND OBJECT_NAME=:6
                 AND (ENABLE IS NULL OR ENABLE<>'NO'))
 AND NOT EXISTS (SELECT 1 FROM SYS.ALL_EXTERNAL_TABLES WHERE OWNER=:7 AND TABLE_NAME=:8)
 THEN 1 ELSE 0 END`

func oracleGuardArgs(owner, name string) []any {
	return []any{owner, name, owner, name, owner, name, owner, name}
}

func oraclePageSource(ctx context.Context, conn *sql.Conn, owner, name string, safe *bool) error {
	var ok int
	err := conn.QueryRowContext(ctx, "SELECT "+oraclePageGuard+" FROM SYS.DUAL", oracleGuardArgs(owner, name)...).Scan(&ok)
	*safe = err == nil && ok == 1
	return err
}

type oraclePageFacts struct {
	settings []string
	columns  []string
	safe     bool
}

func oraclePageContext(ctx context.Context, conn *sql.Conn) ([]string, error) {
	facts, err := readOraclePageFacts(ctx, conn, "", "")
	return facts.settings, err
}

const oracleIdentity = `SELECT 0, SYS_CONTEXT('USERENV','DB_NAME'), SYS_CONTEXT('USERENV','CURRENT_SCHEMA'),
 SYS_CONTEXT('USERENV','CURRENT_USER'), SYS_CONTEXT('USERENV','SESSION_USER'),
 SESSIONTIMEZONE, DBTIMEZONE, NULL, NULL, `
const oracleSettingsRows = ` FROM SYS.DUAL
UNION ALL
SELECT 1, NULL, NULL, NULL, NULL, NULL, NULL, PARAMETER, VALUE, 0 FROM SYS.NLS_SESSION_PARAMETERS`

const oracleFactOrder = " ORDER BY 1, 10, 8"
const oracleSettings = oracleSettingsRows + oracleFactOrder

// Check the previously resolved base table in the worker's own snapshot.
// A missing or ambiguous entry cannot silently turn into a view or synonym.
func oracleBrowseTableContext(ctx context.Context, conn *sql.Conn, owner, name string) (string, error) {
	const tableGuard = `CASE WHEN
 (SELECT COUNT(*) FROM SYS.ALL_TABLES WHERE OWNER=:1 AND TABLE_NAME=:2)=1
 AND NOT EXISTS (SELECT 1 FROM SYS.ALL_VIEWS WHERE OWNER=:3 AND VIEW_NAME=:4)
 THEN 1 ELSE 0 END`
	facts, err := queryOraclePageFacts(ctx, conn, oracleIdentity+tableGuard+oracleSettings, owner, name, owner, name)
	if err != nil {
		return "", err
	}
	if !facts.safe || len(facts.columns) != 0 {
		return "", browseSourceChanged()
	}
	return pageContextJSON(facts.settings), nil
}

// One identity record, followed by NLS settings and, only for an explicitly
// qualified source, its column names. The streams add, never multiply. Keep
// the original setting order and compare the same fingerprint on every replay.
func readOraclePageFacts(ctx context.Context, conn *sql.Conn, owner, name string) (oraclePageFacts, error) {
	query := oracleIdentity + "0" + oracleSettings
	var args []any
	if owner != "" && name != "" {
		query = oracleIdentity + oraclePageGuard + oracleSettingsRows + `
UNION ALL
SELECT 2, NULL, NULL, NULL, NULL, NULL, NULL, COLUMN_NAME, NULL, COLUMN_ID
FROM SYS.ALL_TAB_COLUMNS WHERE OWNER=:9 AND TABLE_NAME=:10` + oracleFactOrder
		args = append(oracleGuardArgs(owner, name), owner, name)
	}
	return queryOraclePageFacts(ctx, conn, query, args...)
}

func queryOraclePageFacts(ctx context.Context, conn *sql.Conn, query string, args ...any) (oraclePageFacts, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return oraclePageFacts{}, err
	}
	defer rows.Close()
	var out oraclePageFacts
	var kind, flag, ordinal int
	var unused any
	var key string
	var value sql.NullString
	seen := make(map[string]bool)
	for rows.Next() {
		if out.settings == nil {
			v := make([]string, 6, 48)
			if err := rows.Scan(&kind, &v[0], &v[1], &v[2], &v[3], &v[4], &v[5], &unused, &unused, &flag); err != nil {
				return oraclePageFacts{}, err
			}
			if kind != 0 || (flag != 0 && flag != 1) {
				return oraclePageFacts{}, errors.New("Invalid Oracle paging identity")
			}
			out.settings, out.safe = v, flag == 1
			continue
		}
		if err := rows.Scan(&kind, &unused, &unused, &unused, &unused, &unused, &unused, &key, &value, &flag); err != nil {
			return oraclePageFacts{}, err
		}
		switch kind {
		case 1:
			if key == "" || !value.Valid || ordinal != 0 || len(out.settings) >= 6+2*1024 ||
				(len(out.settings) > 6 && out.settings[len(out.settings)-2] == key) {
				return oraclePageFacts{}, errors.New("Invalid Oracle paging settings")
			}
			out.settings = append(out.settings, key, value.String)
		case 2:
			if key == "" || flag <= ordinal || seen[key] || len(out.columns) >= 2048 {
				return oraclePageFacts{}, errOraclePageName
			}
			seen[key], ordinal = true, flag
			out.columns = append(out.columns, key)
		default:
			return oraclePageFacts{}, errors.New("Unexpected Oracle paging record")
		}
	}
	if err := rows.Err(); err != nil {
		return oraclePageFacts{}, err
	}
	if len(out.settings) <= 6 {
		return oraclePageFacts{}, errors.New("Unable to verify the paging session context")
	}
	return out, ctx.Err()
}
