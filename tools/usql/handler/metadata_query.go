package handler

import (
	"regexp"
	"strings"
)

// Managed metadata commands compile to one visible SQL statement. They use the
// normal SQL authorization, masking, cancellation and result-reporting path.
// The generic upstream writer can issue further queries based on returned data.
var metadataName = regexp.MustCompile(`^[A-Za-z0-9_*$]+(?:\.[A-Za-z0-9_*$]+)?$`)

func managedMetadataQuery(driver, name, params string) string {
	switch name {
	case "d", "dt", "dv", "dn", "l":
	default:
		return ""
	}
	pattern := strings.TrimSpace(params)
	if pattern != "" && (!metadataName.MatchString(pattern) || name == "l") {
		return ""
	}
	var dbs, schemas, tables, columns, schema, table, kind, tableKind, viewKind, schemaName string
	switch driver {
	case "postgres", "mysql", "oceanbase", "sqlserver":
		schemaName = "schema_name"
		schemas = "SELECT schema_name FROM information_schema.schemata"
		tables = "SELECT table_schema, table_name, table_type FROM information_schema.tables"
		columns = "SELECT table_schema, table_name, column_name, data_type FROM information_schema.columns"
		schema, table, kind = "table_schema", "table_name", "table_type"
		tableKind, viewKind = "'BASE TABLE'", "'VIEW'"
		switch driver {
		case "postgres":
			dbs = "SELECT datname FROM pg_catalog.pg_database"
			pattern = strings.ToLower(pattern)
		case "sqlserver":
			dbs = "SELECT name FROM sys.databases"
		default:
			dbs = schemas
		}
	case "oracle", "oboracle", "dameng":
		schemaName = "username"
		schemas = "SELECT username FROM all_users"
		tables = "SELECT owner, object_name, object_type FROM all_objects"
		columns = "SELECT owner, table_name, column_name, data_type FROM all_tab_columns"
		schema, table, kind = "owner", "object_name", "object_type"
		if name == "d" && pattern != "" {
			table = "table_name"
		}
		tableKind, viewKind = "'TABLE'", "'VIEW'"
		pattern = strings.ToUpper(pattern)
	case "db2":
		schemaName = "RTRIM(schemaname)"
		schemas = "SELECT schemaname FROM syscat.schemata"
		tables = "SELECT tabschema, tabname, type FROM syscat.tables"
		columns = "SELECT tabschema, tabname, colname, typename FROM syscat.columns"
		schema, table, kind = "RTRIM(tabschema)", "RTRIM(tabname)", "type"
		tableKind, viewKind = "'T','U'", "'V','W'"
		pattern = strings.ToUpper(pattern)
	case "clickhouse":
		schemaName = "name"
		schemas = "SELECT name FROM system.databases"
		dbs = schemas
		tables = "SELECT database, name, engine FROM system.tables"
		columns = "SELECT database, table, name, type FROM system.columns"
		schema, table, kind = "database", "name", "engine"
		if name == "d" && pattern != "" {
			table = "table"
		}
		viewKind = "'View','MaterializedView','LiveView','WindowView'"
	default:
		return ""
	}
	if name == "l" {
		if dbs == "" {
			return ""
		}
		return dbs + " ORDER BY 1"
	}
	query := tables
	var conditions []string
	switch name {
	case "dn":
		if strings.Contains(pattern, ".") {
			return ""
		}
		query = schemas
		table = schemaName
	case "d":
		if pattern != "" {
			query = columns
		} else if driver == "oracle" || driver == "oboracle" || driver == "dameng" {
			conditions = append(conditions, kind+" IN ('TABLE','VIEW','SEQUENCE','MATERIALIZED VIEW')")
		}
	case "dt":
		if driver == "clickhouse" {
			conditions = append(conditions, kind+" NOT IN ("+viewKind+")")
		} else {
			conditions = append(conditions, kind+" IN ("+tableKind+")")
		}
	case "dv":
		conditions = append(conditions, kind+" IN ("+viewKind+")")
	}
	if pattern != "" {
		// Only the identifier alphabet above reaches SQL. No quoting,
		// variable expansion or SQL fragments are accepted.
		pattern = strings.ReplaceAll(pattern, "*", "%")
		if namespace, object, ok := strings.Cut(pattern, "."); ok {
			conditions = append(conditions, schema+" LIKE '"+namespace+"'")
			pattern = object
		}
		conditions = append(conditions, table+" LIKE '"+pattern+"'")
	}
	if len(conditions) != 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	if name == "dn" {
		return query + " ORDER BY 1"
	}
	if name == "d" && pattern != "" {
		order := "ordinal_position"
		switch driver {
		case "oracle", "oboracle", "dameng":
			order = "column_id"
		case "db2":
			order = "colno"
		case "clickhouse":
			order = "position"
		}
		return query + " ORDER BY 1, 2, " + order
	}
	return query + " ORDER BY 1, 2"
}
