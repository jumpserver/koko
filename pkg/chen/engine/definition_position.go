package engine

import (
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

// PostgreSQL's Position is relative to the submitted statement, in characters.
// Only report it when that statement maps directly to the editable definition.
func definitionErrorPosition(request sqlservice.ObjectPlanRequest, sentSQL string, err error) int {
	if (request.Action != "create" && request.Action != "edit") || sentSQL == "" {
		return 0
	}
	var native *pgconn.PgError
	if !errors.As(err, &native) || native.Position < 1 || int(native.Position) > utf8.RuneCountInString(sentSQL)+1 {
		return 0
	}
	start := strings.Index(request.Definition, sentSQL)
	if start < 0 || strings.TrimSpace(request.Definition[:start]) != "" {
		return 0
	}
	suffix := strings.TrimSpace(request.Definition[start+len(sentSQL):])
	if suffix != "" && suffix != ";" {
		return 0
	}
	return utf8.RuneCountInString(request.Definition[:start]) + int(native.Position)
}
