package sqlservice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/pingcap/tidb/pkg/parser/mysql"
)

var ErrMySQLProcedureCommentClearUnsupported = errors.New("MySQL cannot clear an existing procedure comment with ALTER PROCEDURE. The current comment is preserved.")

var ErrMySQLFunctionCommentClearUnsupported = errors.New("MySQL cannot clear an existing function comment with ALTER FUNCTION. The current comment is preserved.")
var ErrMySQLRoutineCommentEncoding = errors.New("The routine comment or object name cannot be represented without loss in this MySQL connection.")
var ErrMySQLRoutineCommentTooLong = errors.New("A MySQL routine comment can contain at most 65535 UTF-8 bytes.")

type mysqlDDLHeader struct {
	verb                 string
	name                 string
	kind                 ObjectKind
	replace              bool
	definer              string
	definerStart         int
	verbToken, kindToken token
	nameToken            token
	qualifiedTable       bool
	next                 int
	tokens               []token
}

func mysqlObjectName(ts []token, pos int, db string) (string, string, int, error) {
	if pos >= len(ts) || !ts[pos].ident() {
		return "", "", pos, errors.New("expected an object identifier")
	}
	name := ts[pos].value
	pos++
	if pos < len(ts) && ts[pos].kind == '.' {
		if pos+1 >= len(ts) || !ts[pos+1].ident() {
			return "", "", pos, errors.New("incomplete qualified identifier")
		}
		return name, ts[pos+1].value, pos + 2, nil
	}
	return db, name, pos, nil
}

// Native parsing proves the compound statement boundary. The original header
// tokens independently bind schema, kind, name and DEFINER without splitting
// quoted names or extracting statements from the program body.
func mysqlObjectHeader(sql string, ref ObjectRef, opts AnalyzeOptions) (mysqlDDLHeader, error) {
	var h mysqlDDLHeader
	mode, err := mysql.GetSQLMode(opts.MySQLSQLMode)
	if err != nil {
		return h, err
	}
	for _, tok := range lexMode(sql, dialect.MySQL, mode.HasANSIQuotesMode(), mode.HasNoBackslashEscapesMode()) {
		if tok.kind == 'c' {
			if strings.HasPrefix(tok.text, "/*!") || strings.HasPrefix(tok.text, "/*M!") {
				return h, errors.New("use an explicit native definition without executable comments")
			}
			continue
		}
		h.tokens = append(h.tokens, tok)
	}
	ts := h.tokens
	if len(ts) < 3 || !ts[0].is("CREATE") && !ts[0].is("ALTER") {
		return h, errors.New("expected one CREATE or ALTER object definition")
	}
	h.verb = strings.ToUpper(ts[0].value)
	h.verbToken = ts[0]
	pos := 1
	if pos+1 < len(ts) && ts[pos].is("OR") && ts[pos+1].is("REPLACE") {
		h.replace = true
		pos += 2
	}
	if pos < len(ts) && ts[pos].is("DEFINER") {
		h.definerStart = ts[pos].start
		if pos+2 >= len(ts) || ts[pos+1].kind != '=' {
			return h, errors.New("invalid DEFINER")
		}
		pos += 2
		switch {
		case ts[pos].is("CURRENT_USER"):
			pos++
			if pos+1 < len(ts) && ts[pos].kind == '(' && ts[pos+1].kind == ')' {
				pos += 2
			}
		default:
			if !ts[pos].ident() && ts[pos].kind != 's' {
				return h, errors.New("invalid DEFINER account")
			}
			pos++
			if pos+1 < len(ts) && ts[pos].kind == '@' {
				pos += 2
			}
		}
		h.definer = sql[h.definerStart:ts[pos-1].end]
	}
	if pos >= len(ts) || !ts[pos].is(string(ref.Kind)) {
		return h, errors.New("definition kind differs from the selected object")
	}
	h.kind = ref.Kind
	h.kindToken = ts[pos]
	pos++
	if pos >= len(ts) || ts[pos].is("IF") {
		return h, errors.New("provide a strict object definition without IF EXISTS or IF NOT EXISTS")
	}
	h.nameToken = ts[pos]
	db, name, next, err := mysqlObjectName(ts, pos, ref.Database)
	if err != nil || db != ref.Database {
		return h, errors.New("definition identity differs from the selected object")
	}
	if ref.Name == "" && (ref.Kind.IsRoutine() || ref.Kind == TriggerKind) && h.verb == "CREATE" {
		if h.replace || h.definer != "" || next != pos+3 || !validObjectName(name) || utf8.RuneCountInString(name) > 64 {
			return h, fmt.Errorf("use a schema-qualified CREATE %s with the current account as definer", strings.ToUpper(string(ref.Kind)))
		}
	} else if name != ref.Name {
		return h, errors.New("definition identity differs from the selected object")
	}
	h.name = name
	h.next = next
	if ref.Kind == TriggerKind {
		start := next
		for start < len(ts) && !ts[start].is("ON") {
			start++
		}
		tableDB, table, end, err := mysqlObjectName(ts, start+1, ref.Database)
		h.qualifiedTable = end == start+4
		if err != nil || tableDB != ref.Database || table != ref.Table {
			return h, errors.New("trigger definition targets a different table")
		}
	}
	return h, nil
}

func mysqlQualified(ref ObjectRef) string {
	return mysqlObjectIdent(ref.Database) + "." + mysqlObjectIdent(ref.Name)
}
func mysqlObjectIdent(name string) string { return quoteIdentifier(name, dialect.MySQL, '`') }

// Verify an explicit ordering anchor before a replacement can remove the
// original trigger. Both the anchor and its table must be visible here.
func checkMySQLTriggerAnchor(ctx context.Context, conn *sql.Conn, p MySQLObjectProfile, ref ObjectRef, h mysqlDDLHeader) error {
	t := h.tokens
	for i := h.next; i+3 < len(t); i++ {
		if !t[i].is("FOR") || !t[i+1].is("EACH") || !t[i+2].is("ROW") {
			continue
		}
		if !t[i+3].is("FOLLOWS") && !t[i+3].is("PRECEDES") {
			return nil
		}
		if i+4 >= len(t) || !t[i+4].ident() || t[i+4].value == ref.Name {
			return errors.New("choose another trigger as the ordering anchor")
		}
		anchor := ref
		anchor.Name = t[i+4].value
		props, err := myObjectProperties(ctx, conn, p, anchor)
		if err != nil {
			return err
		}
		if !t[h.next].is(myString(props, "action_timing")) {
			return errors.New("trigger ordering requires the same timing")
		}
		events, _ := props["events"].([]string)
		for j := h.next + 1; j < i && !t[j].is("ON"); j++ {
			if !t[j].is("OR") && !slices.Contains(events, strings.ToUpper(t[j].value)) {
				return errors.New("trigger ordering requires the same event")
			}
		}
		return nil
	}
	return nil
}

func mysqlRestoreTriggerOrder(source string, h mysqlDDLHeader, detail ObjectDetail, confirmReorder bool) (string, error) {
	previous, _ := detail.Properties["previous_trigger"].(string)
	next, _ := detail.Properties["next_trigger"].(string)
	if h.next+1 >= len(h.tokens) || !h.tokens[h.next].is(myString(detail.Properties, "action_timing")) {
		return source, nil
	}
	var proposed []string
	for i := h.next + 1; i < len(h.tokens) && !h.tokens[i].is("ON"); i++ {
		if !h.tokens[i].is("OR") {
			proposed = append(proposed, strings.ToUpper(h.tokens[i].value))
		}
	}
	existing, _ := detail.Properties["events"].([]string)
	slices.Sort(proposed)
	existing = slices.Clone(existing)
	slices.Sort(existing)
	if !slices.Equal(existing, proposed) {
		return source, nil // An explicit timing/event change selects a new ordering group.
	}
	for i := h.next; i+2 < len(h.tokens); i++ {
		t := h.tokens
		if t[i].is("FOR") && t[i+1].is("EACH") && t[i+2].is("ROW") {
			if i+3 < len(t) && (t[i+3].is("FOLLOWS") || t[i+3].is("PRECEDES")) {
				if confirmReorder {
					return "", errors.New("choose either an ordering anchor or database-default ordering")
				}
				return source, nil
			}
			if mixed, _ := detail.Properties["trigger_order_requires_choice"].(bool); mixed {
				if !confirmReorder {
					return "", errors.New("overlapping trigger events require an explicit FOLLOWS or PRECEDES anchor or acceptance of the database-default ordering")
				}
				return source, nil
			}
			relation, name := "FOLLOWS", previous
			if name == "" {
				relation, name = "PRECEDES", next
			}
			if name == "" {
				return source, nil
			}
			at := t[i+2].end
			return source[:at] + " " + relation + " " + mysqlObjectIdent(name) + source[at:], nil
		}
	}
	return "", errors.New("trigger requires FOR EACH ROW")
}

func mysqlPlanDDL(req ObjectPlanRequest, profile MySQLObjectProfile, opts AnalyzeOptions, detail ObjectDetail, old ObjectDefinition, obOwner bool) ([]ObjectStep, error) {
	source := req.Definition
	header, err := mysqlObjectHeader(source, req.Ref, opts)
	if err != nil {
		return nil, err
	}
	if req.Action == "create" {
		if header.verb != "CREATE" || header.replace {
			return nil, errors.New("first creation requires a strict CREATE")
		}
		if profile.triggerSourceEditor() && req.Ref.Kind == TriggerKind && (header.definer != "" || header.nameToken.start == header.tokens[header.next-1].start || !header.qualifiedTable) {
			return nil, errors.New("use a schema-qualified CREATE TRIGGER and parent table with the current account as definer")
		}
		if profile.nativeMySQL && req.Ref.Kind == FunctionKind && (header.definer != "" || header.nameToken.start == header.tokens[header.next-1].start) {
			return nil, errors.New("use a schema-qualified CREATE FUNCTION with the current account as definer")
		}
		return []ObjectStep{{SQL: source}}, nil
	}
	if profile.nativeMySQL && (req.Ref.Kind == TriggerKind || req.Ref.Kind == FunctionKind && (!profile.native84() || req.Comment == nil)) {
		return nil, ErrCatalogUnsupported
	}
	if profile.nativeMySQL && req.Ref.Kind.IsRoutine() {
		// Native MySQL cannot replace a procedure body without dropping it.
		// Only an explicit COMMENT change is admitted for an existing procedure.
		tail := header.tokens[header.next:]
		if len(tail) > 0 && tail[len(tail)-1].kind == ';' {
			tail = tail[:len(tail)-1]
		}
		if header.verb != "ALTER" || header.definer != "" || header.replace || len(tail) != 2 || !tail[0].is("COMMENT") || tail[1].kind != 's' || !tail[1].closed {
			return nil, errors.New("existing MySQL routine source is read-only; only its comment can be changed")
		}
		// MySQL accepts COMMENT '' but keeps the previous dictionary value.
		if tail[1].value == "" && myString(detail.Properties, "routine_comment") != "" {
			if req.Ref.Kind == FunctionKind {
				return nil, ErrMySQLFunctionCommentClearUnsupported
			}
			return nil, ErrMySQLProcedureCommentClearUnsupported
		}
		return []ObjectStep{{SQL: source}}, nil
	}
	if header.verb == "ALTER" && req.Ref.Kind == TriggerKind {
		return nil, ErrCatalogUnsupported
	}
	if header.verb == "ALTER" && req.Ref.Kind.IsRoutine() {
		return []ObjectStep{{SQL: source}}, nil
	}
	original, err := mysqlObjectHeader(old.Text, req.Ref, opts)
	if err != nil {
		return nil, errors.New("the native original definition cannot be verified for replacement")
	}
	if req.Ref.Kind == TriggerKind {
		source, err = mysqlRestoreTriggerOrder(source, header, detail, req.ConfirmTriggerReorder)
		if err != nil {
			return nil, err
		}
	}
	if profile.Product == dialect.OceanBaseMySQL && req.Ref.Kind == TriggerKind {
		if !obOwner || old.Environment["collation_connection"] == "" || old.Environment["database_collation"] == "" ||
			(header.definer != "" && header.definer != original.definer) {
			return nil, ErrCatalogUnsupported
		}
		// The native default preserves this owner's identity without requiring
		// a global privilege for the explicit DEFINER emitted by SHOW CREATE.
		if header.definer != "" {
			source = source[:header.definerStart] + source[header.definerStart+len(header.definer):]
		}
	} else if header.definer == "" && original.definer != "" {
		at := header.kindToken.start
		source = source[:at] + original.definer + " " + source[at:]
	}
	if req.Ref.Kind == "event" {
		// RENAME has a distinct target and is admitted only as an explicit action.
		for i := header.next; i < len(header.tokens); i++ {
			if header.tokens[i].is("DO") {
				break
			}
			if header.tokens[i].is("RENAME") {
				return nil, errors.New("use the event Rename action")
			}
		}
		if header.verb == "CREATE" {
			source = source[:header.verbToken.start] + "ALTER" + source[header.verbToken.end:]
		}
		return []ObjectStep{{SQL: source}}, nil
	}
	if profile.Product == dialect.MariaDB {
		if !header.replace {
			at := header.verbToken.end
			source = source[:at] + " OR REPLACE" + source[at:]
		}
		return []ObjectStep{{SQL: source, ReplacesExisting: true}}, nil
	}
	if header.replace {
		return nil, errors.New("replacement requires a strict CREATE after DROP")
	}
	return []ObjectStep{{SQL: "DROP " + strings.ToUpper(string(req.Ref.Kind)) + " " + mysqlQualified(req.Ref)}, {SQL: source}}, nil
}

func mysqlEventAlter(ref ObjectRef, def ObjectDefinition, opts AnalyzeOptions, suffix string, obOwner bool) (ObjectStep, error) {
	if def.Status == "restricted" {
		return ObjectStep{}, ErrCatalogForbidden
	}
	if def.Status == "unsupported" {
		if !obOwner {
			return ObjectStep{}, ErrCatalogUnsupported
		}
		return ObjectStep{SQL: "ALTER EVENT " + mysqlQualified(ref) + " " + suffix}, nil
	}
	h, err := mysqlObjectHeader(def.Text, ref, opts)
	if err != nil || h.definer == "" {
		return ObjectStep{}, errors.New("an original native event DEFINER is required")
	}
	return ObjectStep{SQL: fmt.Sprintf("ALTER %s EVENT %s %s", h.definer, mysqlQualified(ref), suffix)}, nil
}

// Native 8.4 ALTER ... COMMENT retains the routine's stored creation context.
// Require full, independently consistent metadata and a lossless SQL literal.
// Empty SQL mode is valid. Missing creation environment fields are not.
func checkMySQLRoutineComment(env mysqlPlanContext, req ObjectPlanRequest, old ObjectDefinition, detail ObjectDetail, opts AnalyzeOptions) error {
	if old.Status != "complete" || old.Version == "" || old.Text == "" || !utf8.ValidString(old.Text) {
		return ErrCatalogForbidden
	}
	for _, key := range []string{"sql_mode", "character_set_client", "collation_connection", "database_collation"} {
		stored, ok := old.Environment[key]
		catalog, visible := detail.Properties[key].(string)
		if !ok || !visible || stored != catalog || key != "sql_mode" && stored == "" {
			return ErrCatalogForbidden
		}
	}
	for _, key := range []string{"definer", "security_type", "sql_data_access", "is_deterministic", "routine_type"} {
		if myString(detail.Properties, key) == "" {
			return ErrCatalogForbidden
		}
	}
	if _, ok := detail.Properties["routine_comment"].(string); !ok {
		return ErrCatalogForbidden
	}
	if known, _ := detail.Properties["parameters_available"].(bool); !known {
		return ErrCatalogForbidden
	}
	if req.Ref.Kind == FunctionKind && myString(detail.Properties, "return_type") == "" {
		return ErrCatalogForbidden
	}
	// SHOW CREATE and the catalog baseline must reach this UTF-8 Go application
	// without result-set conversion replacing existing characters.
	switch strings.ToLower(env.ResultCharset) {
	case "utf8", "utf8mb3", "utf8mb4":
	default:
		return ErrMySQLRoutineCommentEncoding
	}
	var comment string
	if req.Comment != nil {
		comment = *req.Comment
	} else {
		// Legacy procedure requests can supply the original single ALTER syntax.
		h, err := mysqlObjectHeader(req.Definition, req.Ref, opts)
		if err != nil {
			return err
		}
		if h.next+1 >= len(h.tokens) || !h.tokens[h.next].is("COMMENT") || h.tokens[h.next+1].kind != 's' {
			return ErrCatalogUnsupported
		}
		literal := h.tokens[h.next+1]
		mode, err := mysql.GetSQLMode(opts.MySQLSQLMode)
		if err != nil {
			return err
		}
		if !mode.HasNoBackslashEscapesMode() {
			for i := 1; i+1 < len(literal.text); i++ {
				if literal.text[i] == 92 {
					i++
					if literal.text[i] == '0' {
						return ErrMySQLRoutineCommentEncoding
					}
				}
			}
		}
		comment = literal.value
	}
	if len(comment) > 65535 {
		return ErrMySQLRoutineCommentTooLong
	}
	if !utf8.ValidString(comment) || strings.IndexFunc(comment, func(r rune) bool { return r == 0 || r > 0xffff }) >= 0 {
		return ErrMySQLRoutineCommentEncoding
	}
	// Go sends SQL as UTF-8. Non-ASCII SQL needs a lossless client and
	// connection encoding; ASCII itself is shared by MySQL client charsets.
	if strings.IndexFunc(req.Ref.Database+req.Ref.Name+comment, func(r rune) bool { return r > 127 }) >= 0 {
		client := strings.ToLower(env.Charset)
		collation := strings.ToLower(env.Collation)
		if (client != "utf8" && client != "utf8mb3" && client != "utf8mb4") ||
			!(strings.HasPrefix(collation, "utf8_") || strings.HasPrefix(collation, "utf8mb3_") || strings.HasPrefix(collation, "utf8mb4_")) {
			return ErrMySQLRoutineCommentEncoding
		}
	}
	return nil
}
