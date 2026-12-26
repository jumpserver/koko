package engine

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/jumpserver/koko/pkg/chen/core"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

const evidenceLabel = "CHEN_POINT_EVIDENCE"

var (
	pointPredicate   = regexp.MustCompile(`\s+(?i:where)\s+(` + pointName + `)\s*=\s*[0-9]{1,18}$`)
	pointToken       = regexp.MustCompile("^" + pointName + "$")
	errPointEvidence = errors.New("Cannot verify the point result source")
)

// The private last field of a read with in-band source verification
// is consumed before normalizing cells or recording anything for the client.
type pointProof struct {
	analysis   sqlservice.Analysis
	physical   string
	literal    string
	args       []any
	page       *queryPagePlan
	ctx        context.Context
	projection resultProjection
	query      *sqlservice.QueryPageSQL
	backendID  int64
	database   string
	seen       bool
}

func mysqlPointServer(banner string) bool {
	version, suffix, ok := dialect.ParseNumericVersion(banner)
	return ok && version.Major == 8 && suffix == ""
}

// Only the warm MySQL and Oracle forms wrap the user's read. PostgreSQL
// can send its unchanged text and a separate catalog command together.
func (v *Server) planPointProof(s *session, c *console, e *execution) *pointProof {
	d := s.grant.Dialect()
	provider, ok := v.provider.(*core.CoreProvider)
	if !ok {
		return nil
	}
	p := buildPointProof(d, e.sql)
	if p == nil {
		return nil
	}
	if d == dialect.Oracle {
		p.bindOracleInteger()
		if len(p.args) != 1 {
			return nil
		}
	}
	// Preselect only non-interactive, unclassified commands. All texts
	// still pass through authorizeExecution after the normal audit start.
	for _, cmd := range p.controlled([]string{e.sql}) {
		decision, err := provider.AuthorizeCommand(e.ctx, s.grant, core.AuthorizationRequest{SQL: cmd})
		if err != nil || decision != (core.AuthorizationDecision{}) {
			return nil
		}
	}
	p.backendID, p.database, p.ctx = c.backendID, c.context.Database, e.ctx
	p.page.view = QueryPage{Mode: "cache", MaxPageSize: min(1000, v.opts.MaxRows), MaxOffset: browseMaxOffset}
	p.projection.proof = p
	return p
}

// A bound statement cannot hide a literal from an existing command policy.
// Preserve the user text and check both versions of the generated command.
func (p *pointProof) controlled(commands []string) []string {
	if p.literal != "" {
		commands = append(commands, p.literal)
	}
	return append(commands, p.physical)
}

// Only after buildPointProof accepted a single direct equality under the
// Oracle grammar. The literal is at the very end. No string, decimal,
// exponent, operator, identifier or other occurrence can be substituted.
func (p *pointProof) bindOracleInteger() {
	if p.query.Dialect != dialect.Oracle || p.literal != "" {
		return
	}
	text := p.page.original
	i := strings.LastIndexByte(text, '=')
	if i < 1 || !strings.HasSuffix(p.physical, "("+text+") chen_point") {
		return
	}
	digits := strings.TrimLeft(text[i+1:], " \t\r\n\f")
	if len(digits) == 0 || len(digits) > 18 {
		return
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != digits {
		return
	}
	p.literal = p.physical
	p.physical = strings.TrimSuffix(p.literal, digits+") chen_point") + ":1) chen_point"
	p.args = []any{n}
}

func analyzePointRead(d dialect.ID, text string) *pointProof {
	// No literals except an unsigned integer, delimiters, comments,
	// variables, backslash, quotes or mode-dependent operators. The MySQL
	// lexer therefore sees exactly these tokens in every supported mode.
	if (d != dialect.MySQL && d != dialect.Oracle) || len(text) > 1024 || !directPoint.MatchString(text) {
		return nil
	}
	for i := range text {
		if text[i] >= 128 {
			return nil
		}
	}
	where := pointPredicate.FindStringSubmatch(text)
	if where == nil {
		return nil
	}
	var opts sqlservice.AnalyzeOptions
	if d == dialect.MySQL {
		opts.MySQLSQLMode = sqlservice.MySQLPointSyntaxMode
	}
	a, err := sqlservice.AnalyzeForExecution(d, text, opts)
	if err != nil || len(a.Statements) != 1 {
		return nil
	}
	st := a.Statements[0]
	if st.SQL != text || st.Kind != "select" || st.MayWrite || !st.ReturnsRows || len(st.PolicySQL) != 0 || !st.HasQuerySyntax(d, opts) {
		return nil
	}
	q, err := st.QueryPage(d, opts, false)
	if err != nil || len(q.Relations) != 1 || len(q.CTEs) != 0 || len(q.Functions) != 0 || len(q.Types) != 0 {
		return nil
	}
	source, err := st.EditableSource(d, opts)
	if err != nil || source.Star || source.Alias != "" || len(source.Columns) == 0 || len(source.Columns) > 16 ||
		source.Schema != q.Relations[0].Schema || source.Table != q.Relations[0].Name || !pointToken.MatchString(source.Table) ||
		(source.Schema != "" && !pointToken.MatchString(source.Schema)) || (d == dialect.Oracle && source.Schema == "") {
		return nil
	}
	if d == dialect.Oracle {
		if len(q.Scopes) != 1 || q.Scopes[0] == nil || q.Scopes[0].Parent != nil || len(q.Scopes[0].Sources) != 1 {
			return nil
		}
		b := q.Scopes[0].Sources[0]
		if b.Relation == nil || *b.Relation != q.Relations[0] || b.Query != nil || b.Columns != nil {
			return nil
		}
	}
	seen := map[string]bool{}
	for _, col := range source.Columns {
		key := strings.ToUpper(col.Name)
		if col.Name != col.Label || !pointToken.MatchString(col.Name) || key == evidenceLabel || seen[key] {
			return nil
		}
		seen[key] = true
	}
	if !seen[strings.ToUpper(where[1])] {
		return nil
	}
	return &pointProof{analysis: a, query: q, projection: resultProjection{source: source},
		page: &queryPagePlan{original: text, options: opts}}
}

func buildPointProof(d dialect.ID, text string) *pointProof {
	p := analyzePointRead(d, text)
	if p == nil {
		return nil
	}
	source := p.projection.source
	var evidence string
	if d == dialect.MySQL {
		evidence = sqlservice.MySQLPointEvidence(source)
	} else {
		evidence = oraclePointEvidence(source)
	}
	if evidence == "" {
		return nil
	}
	p.physical = "SELECT chen_point.*, " + evidence + " AS " + evidenceLabel + " FROM (" + text + ") chen_point"
	return p
}

// Identifiers have passed both the authoritative parser and the ASCII-only
// token grammar above. None can contain a quote, comment or delimiter.
func oraclePointEvidence(source sqlservice.EditableSource) string {
	owner, name := "'"+source.Schema+"'", "'"+source.Table+"'"
	guard := oraclePageGuard
	for i := 1; i <= 8; i += 2 {
		guard = strings.ReplaceAll(guard, ":"+strconv.Itoa(i), owner)
		guard = strings.ReplaceAll(guard, ":"+strconv.Itoa(i+1), name)
	}
	cols := make([]string, len(source.Columns))
	for i, col := range source.Columns {
		cols[i] = "'" + col.Name + "'"
	}
	return `CASE WHEN ROWNUM=1 THEN JSON_ARRAY(
 SYS_CONTEXT('USERENV','DB_NAME'),SYS_CONTEXT('USERENV','CURRENT_SCHEMA'),
 SYS_CONTEXT('USERENV','CURRENT_USER'),SYS_CONTEXT('USERENV','SESSION_USER'),
 SESSIONTIMEZONE,DBTIMEZONE,
 (SELECT JSON_ARRAYAGG(JSON_ARRAY(PARAMETER,VALUE NULL ON NULL) ORDER BY PARAMETER)
 FROM SYS.NLS_SESSION_PARAMETERS) FORMAT JSON, ` + guard + `,
 (SELECT JSON_ARRAYAGG(COLUMN_NAME ORDER BY COLUMN_ID) FROM SYS.ALL_TAB_COLUMNS
 WHERE OWNER=` + owner + " AND TABLE_NAME=" + name + " AND COLUMN_ID>0 AND COLUMN_NAME IN (" + strings.Join(cols, ",") +
		`)) FORMAT JSON NULL ON NULL RETURNING VARCHAR2(4000)) END`
}

func (p *pointProof) capture(ctx context.Context, data string, cols []Column) error {
	if p.seen || len(data) == 0 || len(data) > 8192 || len(cols) != len(p.projection.source.Columns) {
		return errPointEvidence
	}
	var fields []json.RawMessage
	if err := json.Unmarshal([]byte(data), &fields); err != nil || len(fields) != 9 {
		return errPointEvidence
	}
	var settings [6]string
	for i := range settings {
		if string(fields[i]) == "null" || json.Unmarshal(fields[i], &settings[i]) != nil {
			return errPointEvidence
		}
	}
	pr := &p.projection
	source := &pr.source
	d := p.query.Dialect
	safe := false
	if d == dialect.MySQL {
		var version string
		var id int64
		var count int
		if json.Unmarshal(fields[6], &version) != nil || !mysqlPointServer(version) || json.Unmarshal(fields[7], &id) != nil || id != p.backendID ||
			json.Unmarshal(fields[8], &count) != nil || count < 0 || count > len(cols) {
			return errPointEvidence
		}
		if source.Schema == "" {
			source.Schema = settings[0]
		}
		source.Database = source.Schema
		p.page.options = mysqlAnalyzeOptions(settings[2], version)
		p.query.PositionalAliases = p.page.options.MySQLVersion >= 80031
		for _, col := range source.Columns {
			pr.columns = append(pr.columns, col.Name)
		}
		pr.context = pageContextJSON(settings[:])
		safe = count == len(cols)
	} else {
		var nls [][]string
		var flag int
		if json.Unmarshal(fields[6], &nls) != nil || len(nls) == 0 || len(nls) > 1024 ||
			json.Unmarshal(fields[7], &flag) != nil || (flag != 0 && flag != 1) || json.Unmarshal(fields[8], &pr.columns) != nil {
			return errPointEvidence
		}
		seen := make(map[string]bool)
		values := settings[:]
		for _, pair := range nls {
			if len(pair) != 2 || pair[0] == "" || pair[1] == "" || seen[pair[0]] {
				return errPointEvidence
			}
			seen[pair[0]] = true
			values = append(values, pair...)
		}
		source.Database = p.database
		if source.Database == "" {
			source.Database = settings[1]
		}
		pr.context = pageContextJSON(values)
		safe = flag == 1 && len(pr.columns) == len(cols)
		if safe && validateOracleColumnBindings(ctx, nil, d, p.query.Scopes, pr) != nil {
			safe = false
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !safe || !pr.matches(cols) {
		pr.columns = nil
		if err := p.requireConfirmation(); err != nil {
			return err
		}
	}
	p.finish(pr.context)
	return nil
}

func (p *pointProof) requireConfirmation() error {
	q, err := p.analysis.Statements[0].QueryPage(p.query.Dialect, p.page.options, true)
	if err != nil {
		return errPointEvidence
	}
	p.query = q
	p.page.view.RequiresReexecution = true
	return nil
}

func (p *pointProof) finish(fingerprint string) {
	p.seen = true
	p.page.context, p.page.query = fingerprint, p.query
	p.page.view.Supported, p.page.view.ScopeID = true, newID("qpage_")
}

// No data row means the scalar proof did not arrive. Only after the result
// has drained, collect fresh context for an explicitly confirmed new read.
// Do not infer that this proves the original target or repeat user SQL.
func (p *pointProof) empty(ctx context.Context, c *console) error {
	var fingerprint string
	if p.query.Dialect == dialect.MySQL {
		state, err := readMySQLSession(ctx, c.conn)
		if err != nil {
			return err
		}
		if state.backendID != p.backendID {
			return errPointEvidence
		}
		fingerprint, p.page.options = state.fingerprint, state.options
	} else {
		value, _, err := readQueryPageContext(ctx, c, dialect.Oracle)
		if err != nil {
			return err
		}
		fingerprint = value
	}
	if err := p.requireConfirmation(); err != nil {
		return err
	}
	p.finish(fingerprint)
	return nil
}
