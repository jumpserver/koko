package sqlservice

import (
	"context"
	"database/sql"

	"github.com/jumpserver/koko/pkg/chen/dialect"
)

// OracleResultColumns reads the session facts and the current physical column
// order after a qualified browse. The result carries no key or write evidence.
func OracleResultColumns(ctx context.Context, conn *sql.Conn, database, owner, name string) (EditTable, []string, error) {
	const d = dialect.Oracle
	if err := validateCatalogInput(conn, d, database, owner, name); err != nil {
		return EditTable{}, nil, err
	}
	if owner == "" || name == "" {
		return EditTable{}, nil, ErrCatalogNotFound
	}
	ctx, cancel := MetadataContext(ctx, d)
	defer cancel()
	if err := catalogDatabaseAccess(ctx, conn, d, database); err != nil {
		return EditTable{}, nil, err
	}
	snapshot := BrowseSnapshot{EditTable: EditTable{Database: database, Schema: owner, Table: name}}
	q, args := openBrowseSQL(d, snapshot.EditTable)
	if err := ctx.Err(); err != nil {
		return EditTable{}, nil, err
	}
	rows, err := conn.QueryContext(ctx, q, args...)
	if err != nil {
		return EditTable{}, nil, err
	}
	err = scanBrowseMetadata(rows, d, &snapshot)
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return EditTable{}, nil, err
	}
	if err = ctx.Err(); err != nil {
		return EditTable{}, nil, err
	}
	if snapshot.View || len(snapshot.Columns) == 0 || len(snapshot.Settings) <= 6 {
		return EditTable{}, nil, ErrNotEditable
	}
	for i := range snapshot.Columns {
		snapshot.Columns[i].Supported = false
	}
	return snapshot.EditTable, snapshot.Settings, nil
}
