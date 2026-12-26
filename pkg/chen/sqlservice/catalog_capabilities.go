package sqlservice

import (
	"context"
	"database/sql"

	"github.com/jumpserver/koko/pkg/chen/dialect"
)

// A collection advertises the operations implemented by this Catalog API.
// Every read still checks visibility on its actual database connection.
type CatalogCollection struct {
	Kinds   []ObjectKind `json:"kinds"`
	Actions []string     `json:"actions"`
}

type CatalogCapabilities struct {
	Version     int                          `json:"version"`
	Collections map[string]CatalogCollection `json:"collections"`
}

func ReadCatalogCapabilities(ctx context.Context, conn *sql.Conn, d dialect.ID, database string) (CatalogCapabilities, error) {
	var result CatalogCapabilities
	if err := validateCatalogInput(conn, d, database); err != nil {
		return result, err
	}
	var version int
	if d == dialect.PostgreSQL {
		const query = `SELECT pg_catalog.current_setting('server_version_num')::integer WHERE pg_catalog.current_database() = $1`
		err := conn.QueryRowContext(ctx, query, database).Scan(&version)
		if err == sql.ErrNoRows {
			return result, ErrCatalogForbidden
		}
		if err != nil {
			return result, err
		}
	} else if !d.UsesMySQLSyntax() {
		if err := catalogDatabaseAccess(ctx, conn, d, database); err != nil {
			return result, err
		}
	}
	result = CatalogCapabilities{Version: 2, Collections: map[string]CatalogCollection{
		"relation": {Kinds: []ObjectKind{"table", "view"}, Actions: []string{"list"}},
	}}
	if d.UsesMySQLSyntax() {
		profile, e := readMySQLObjectProfile(ctx, conn, d, database)
		if e != nil {
			return CatalogCapabilities{}, e
		}
		profile.addCollections(&result)
	}
	if d == dialect.PostgreSQL {
		if version >= 100000 {
			kinds := []ObjectKind{FunctionKind}
			if version >= 110000 {
				kinds = append(kinds, ProcedureKind)
			}
			result.Collections["all"] = CatalogCollection{Kinds: append(append([]ObjectKind{"table", "view"}, kinds...), TriggerKind), Actions: []string{"list"}}
			result.Collections["routine"] = CatalogCollection{Kinds: kinds, Actions: []string{"list", "inspect", "definition", "create", "edit", "rename", "drop", "invoke"}}
			actions := []string{"list", "inspect", "definition", "create", "rename", "drop", "setState"}
			if version >= 140000 {
				actions = append(actions, "edit", "sourceEditor")
			}
			result.Collections["trigger"] = CatalogCollection{Kinds: []ObjectKind{TriggerKind}, Actions: actions}
		}
	}
	return result, nil
}
