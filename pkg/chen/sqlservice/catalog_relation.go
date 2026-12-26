package sqlservice

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jumpserver/koko/pkg/chen/dialect"
)

// CatalogRelation is the table/view projection used by browsing, completion
// and table operations. ObjectType retains the native relation subtype.
type CatalogRelation struct {
	Database         string `json:"database"`
	Schema           string `json:"schema"`
	Name             string `json:"name"`
	Kind             string `json:"kind"`
	ObjectType       string `json:"object_type"`
	Comment          string `json:"comment"`
	CanCreateTrigger bool   `json:"can_create_trigger,omitempty"`
}

type CatalogRelationRequest struct {
	Database, Schema, Kind, Query, AfterSchema, AfterName string
	Limit                                                 int
}

// The original exported names describe the relation projection of /catalog/objects.
type CatalogObject = CatalogRelation
type CatalogObjectRequest = CatalogRelationRequest

func ObjectRows(ctx context.Context, conn *sql.Conn, d dialect.ID, req CatalogObjectRequest) ([]CatalogObject, error) {
	return RelationRows(ctx, conn, d, req)
}

func CatalogObjectAccess(ctx context.Context, conn *sql.Conn, d dialect.ID, schema, table string) error {
	return CatalogRelationAccess(ctx, conn, d, schema, table)
}

const postgresRelationProjection = `pg_catalog.current_database(), n.nspname, c.relname,
CASE WHEN c.relkind IN ('v', 'm') THEN 'view' ELSE 'table' END,
CASE c.relkind WHEN 'm' THEN 'materialized_view' WHEN 'f' THEN 'foreign_table' WHEN 'p' THEN 'partitioned_table' WHEN 'v' THEN 'view' ELSE 'table' END`

// On native MySQL the dictionary exposes existing triggers only to grantees
// with TRIGGER on the owning table. For empty tables use positive grant
// evidence for the current account or an enabled role. A global grant is not
// evidence for a particular schema when partial revokes are enabled.
const mysqlTriggerAccount = `CONCAT(QUOTE(LEFT(CURRENT_USER(), CHAR_LENGTH(CURRENT_USER()) -
 CHAR_LENGTH(SUBSTRING_INDEX(CURRENT_USER(),'@',-1)) - 1)), '@', QUOTE(SUBSTRING_INDEX(CURRENT_USER(),'@',-1)))`

const mysqlTriggerParentPermission = `t.TABLE_TYPE='BASE TABLE' AND t.TABLE_SCHEMA NOT IN ('mysql','sys','performance_schema','information_schema') AND (
 EXISTS (SELECT 1 FROM information_schema.TRIGGERS tr WHERE tr.EVENT_OBJECT_SCHEMA=t.TABLE_SCHEMA AND tr.EVENT_OBJECT_TABLE=t.TABLE_NAME
  AND BINARY tr.EVENT_OBJECT_SCHEMA=BINARY t.TABLE_SCHEMA AND BINARY tr.EVENT_OBJECT_TABLE=BINARY t.TABLE_NAME)
 OR EXISTS (SELECT 1 FROM information_schema.TABLE_PRIVILEGES p WHERE p.PRIVILEGE_TYPE='TRIGGER'
  AND BINARY p.GRANTEE=BINARY ` + mysqlTriggerAccount + ` AND BINARY p.TABLE_SCHEMA=BINARY t.TABLE_SCHEMA AND BINARY p.TABLE_NAME=BINARY t.TABLE_NAME)
 OR EXISTS (SELECT 1 FROM information_schema.SCHEMA_PRIVILEGES p WHERE p.PRIVILEGE_TYPE='TRIGGER'
  AND BINARY p.GRANTEE=BINARY ` + mysqlTriggerAccount + ` AND BINARY p.TABLE_SCHEMA=BINARY t.TABLE_SCHEMA)
 OR (@@global.partial_revokes=0 AND EXISTS (SELECT 1 FROM information_schema.USER_PRIVILEGES p WHERE p.PRIVILEGE_TYPE='TRIGGER'
  AND BINARY p.GRANTEE=BINARY ` + mysqlTriggerAccount + `))
 OR EXISTS (SELECT 1 FROM information_schema.ROLE_TABLE_GRANTS p JOIN information_schema.ENABLED_ROLES r
  ON BINARY r.ROLE_NAME=BINARY p.GRANTEE AND BINARY r.ROLE_HOST=BINARY p.GRANTEE_HOST WHERE p.PRIVILEGE_TYPE='TRIGGER'
  AND BINARY p.TABLE_SCHEMA=BINARY t.TABLE_SCHEMA AND BINARY p.TABLE_NAME=BINARY t.TABLE_NAME))`

// Browsing relations needs only the server family and release, not the full
// routines/events dictionary contract. Other products keep their projection.
func mysqlTriggerParentProjection(ctx context.Context, conn *sql.Conn) bool {
	var version, distribution string
	if err := conn.QueryRowContext(CatalogQueryContext(ctx), "SELECT VERSION(), @@version_comment").Scan(&version, &distribution); err != nil {
		return false
	}
	v, _, ok := dialect.ParseNumericVersion(version)
	return ok && (MySQLObjectProfile{nativeMySQL: nativeMySQLDistribution(version, distribution), Version: v}).triggerSourceEditor()
}

func RelationRows(ctx context.Context, conn *sql.Conn, d dialect.ID, req CatalogRelationRequest) ([]CatalogRelation, error) {
	items := []CatalogRelation{}
	if err := validateCatalogInput(conn, d, req.Database, req.Schema, req.Query, req.AfterSchema, req.AfterName); err != nil {
		return items, err
	}
	if req.Kind != "" && req.Kind != "table" && req.Kind != "view" {
		return items, fmt.Errorf("catalog kind must be table or view")
	}
	ctx, cancel := catalogReadContext(ctx)
	defer cancel()
	// PostgreSQL already filters every row by current_database() and the
	// authenticated user's visible schemas. Only an empty page is ambiguous.
	if d != dialect.PostgreSQL {
		if err := catalogScopeAccess(ctx, conn, d, req.Database, req.Schema); err != nil {
			return items, err
		}
	}
	withTriggerPrivilege := d == dialect.PostgreSQL
	var rows *sql.Rows
	var err error
	if usesCatalogObjectSource(d) {
		var query catalogQuery
		var clickHouse *clickHouseCapabilities
		if d == dialect.ClickHouse {
			clickHouse, err = probeClickHouseCapabilities(ctx, conn, "objects")
			if err != nil {
				return items, err
			}
		}
		query, err = catalogRelationQuery(d, req, false, catalogLimit(req.Limit)+1, clickHouse)
		if err == nil {
			rows, err = queryCatalogRows(ctx, conn, d, query.SQL, query.Args...)
		}
	} else if d.UsesMySQLSyntax() {
		// Relation visibility is supplied by the native dictionary.
		extra := ""
		if d == dialect.MySQL && req.Kind != "view" && mysqlTriggerParentProjection(ctx, conn) {
			withTriggerPrivilege = true
			extra = ", " + mysqlTriggerParentPermission
		}
		schemaMatch := "BINARY TABLE_SCHEMA = BINARY ?"
		args := []any{req.Database}
		if d == dialect.MySQL || d == dialect.MariaDB {
			// Let the dictionary narrow the schema before the exact check.
			schemaMatch = "TABLE_SCHEMA = ? AND " + schemaMatch
			args = append(args, req.Database)
		}
		args = append(args, req.Kind, req.Kind, req.Kind, catalogSearch(req.Query), req.AfterSchema, req.AfterSchema, req.AfterName, catalogLimit(req.Limit)+1)
		rows, err = conn.QueryContext(CatalogQueryContext(ctx), `SELECT TABLE_SCHEMA, TABLE_SCHEMA, TABLE_NAME,
CASE WHEN TABLE_TYPE = 'VIEW' THEN 'view' ELSE 'table' END,
CASE WHEN TABLE_TYPE = 'VIEW' THEN 'view' ELSE 'table' END, COALESCE(TABLE_COMMENT, '')`+extra+`
FROM information_schema.TABLES t
WHERE `+schemaMatch+` AND TABLE_TYPE IN ('BASE TABLE', 'VIEW', 'SYSTEM VIEW', 'SYSTEM VERSIONED')
AND (? = '' OR (? = 'table' AND TABLE_TYPE <> 'VIEW') OR (? = 'view' AND TABLE_TYPE = 'VIEW'))
AND TABLE_NAME LIKE ? ESCAPE '!'
AND (BINARY TABLE_SCHEMA > BINARY ? OR (BINARY TABLE_SCHEMA = BINARY ? AND BINARY TABLE_NAME > BINARY ?))
ORDER BY BINARY TABLE_SCHEMA, BINARY TABLE_NAME LIMIT ?`, args...)
	} else {
		rows, err = conn.QueryContext(ctx, `SELECT `+postgresRelationProjection+`,
COALESCE(pg_catalog.obj_description(c.oid, 'pg_class'), ''),
pg_catalog.current_setting('server_version_num')::integer >= 140000 AND c.relkind='r'
AND NOT COALESCE((pg_catalog.to_jsonb(c)->>'relispartition')::boolean, false)
AND pg_catalog.has_schema_privilege(n.oid,'USAGE') AND pg_catalog.has_table_privilege(c.oid,'TRIGGER')
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE pg_catalog.current_database() = $1 AND c.relkind IN ('r', 'p', 'v', 'm', 'f')
AND ($2 = '' OR n.nspname = $2) AND n.nspname IN (SELECT schema_name FROM information_schema.schemata)
AND ($3 = '' OR ($3 = 'table' AND c.relkind IN ('r', 'p', 'f')) OR ($3 = 'view' AND c.relkind IN ('v', 'm')))
AND c.relname ILIKE $4 ESCAPE '!'
AND (n.nspname, c.relname) > ($5::pg_catalog.name, $6::pg_catalog.name)
ORDER BY n.nspname, c.relname LIMIT $7`, req.Database, req.Schema, req.Kind, catalogSearch(req.Query), req.AfterSchema, req.AfterName, catalogLimit(req.Limit)+1)
	}
	if err != nil {
		return items, fmt.Errorf("list catalog objects: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		item, err := scanCatalogRelation(rows, withTriggerPrivilege)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return items, err
	}
	if d == dialect.PostgreSQL && len(items) == 0 {
		if err := rows.Close(); err != nil {
			return items, err
		}
		return items, catalogScopeAccess(ctx, conn, d, req.Database, req.Schema)
	}
	return items, nil
}

func scanCatalogRelation(rows *sql.Rows, withTriggerPrivilege bool) (CatalogRelation, error) {
	var relation CatalogRelation
	var comment sql.NullString
	fields := []any{&relation.Database, &relation.Schema, &relation.Name, &relation.Kind, &relation.ObjectType, &comment}
	if withTriggerPrivilege {
		fields = append(fields, &relation.CanCreateTrigger)
	}
	err := rows.Scan(fields...)
	relation.Comment = comment.String
	return relation, err
}
