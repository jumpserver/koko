package sqlservice

import (
	"context"
	"database/sql"
	"slices"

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
	if err := validateCatalogInput(conn, d, database); err != nil {
		return CatalogCapabilities{}, err
	}
	result := CatalogCapabilities{Version: 2, Collections: map[string]CatalogCollection{
		"relation": {Kinds: []ObjectKind{"table", "view"}, Actions: []string{"list"}},
	}}
	// The MySQL and PostgreSQL probes verify the database in the same
	// query that identifies the server. Other catalogs check it directly.
	switch {
	case d.UsesMySQLSyntax():
		profile, err := readMySQLObjectProfile(ctx, conn, d, database)
		if err != nil {
			return CatalogCapabilities{}, err
		}
		profile.addCollections(&result)
	case d == dialect.PostgreSQL:
		var version int
		const query = `SELECT pg_catalog.current_setting('server_version_num')::integer WHERE pg_catalog.current_database() = $1`
		err := conn.QueryRowContext(ctx, query, database).Scan(&version)
		if err == sql.ErrNoRows {
			return CatalogCapabilities{}, ErrCatalogForbidden
		}
		if err != nil {
			return CatalogCapabilities{}, err
		}
		result.addPostgreSQLCollections(version)
	default:
		if err := catalogDatabaseAccess(ctx, conn, d, database); err != nil {
			return CatalogCapabilities{}, err
		}
		return result, nil
	}
	// Preserve native cursor order and advertise combined search only
	// when this database exposes at least one program kind.
	relations := result.Collections["relation"].Kinds
	kinds := slices.Concat(relations, result.Collections["routine"].Kinds,
		result.Collections["trigger"].Kinds, result.Collections["event"].Kinds)
	if len(kinds) > len(relations) {
		result.Collections["all"] = CatalogCollection{Kinds: kinds, Actions: []string{"list"}}
	}
	return result, nil
}

func (c *CatalogCapabilities) addPostgreSQLCollections(version int) {
	if version < 100000 {
		return
	}
	kinds := []ObjectKind{FunctionKind}
	if version >= 110000 {
		kinds = append(kinds, ProcedureKind)
	}
	c.Collections["routine"] = CatalogCollection{Kinds: kinds, Actions: []string{"list", "inspect", "definition", "create", "edit", "rename", "drop", "invoke"}}
	actions := []string{"list", "inspect", "definition", "create", "rename", "drop", "setState"}
	if version >= 140000 {
		actions = append(actions, "edit", "sourceEditor")
	}
	c.Collections["trigger"] = CatalogCollection{Kinds: []ObjectKind{TriggerKind}, Actions: actions}
}
