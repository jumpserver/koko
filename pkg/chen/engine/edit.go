package engine

// Grid editing deliberately uses a separate, server-owned plan. A browser never
// supplies table identifiers, predicates, original primary keys or executable SQL.
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jumpserver/koko/pkg/chen/core"
	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

type EditOutcome struct {
	PlanID            string `json:"plan_id"`
	NotSent           bool   `json:"not_sent,omitempty"`
	ChangesApplied    bool   `json:"changes_applied"`
	DatabaseCommitted bool   `json:"database_committed"`
	Outcome           string `json:"outcome"`
	AffectedRows      int    `json:"affected_rows"`
	RefreshRequired   bool   `json:"refresh_required"`
}
type editBrowse struct {
	Schema, Table string
	plan          *browsePlan
}
type editColumnView struct {
	Index        int    `json:"index"`
	Name         string `json:"name"`
	DataType     string `json:"data_type"`
	Editable     bool   `json:"editable"`
	Insertable   bool   `json:"insertable"`
	Nullable     bool   `json:"nullable"`
	PrimaryKey   bool   `json:"primary_key"`
	Generated    bool   `json:"generated"`
	HasDefault   bool   `json:"has_default"`
	DefaultValue string `json:"default_value,omitempty"`
	Reason       string `json:"reason,omitempty"`
}
type editMetadataView struct {
	Supported bool             `json:"supported"`
	Reason    string           `json:"reason,omitempty"`
	Mode      string           `json:"mode"`
	Schema    string           `json:"schema"`
	Table     string           `json:"table"`
	Columns   []editColumnView `json:"columns"`
	RowRefs   []string         `json:"row_refs"`
	Offset    int              `json:"offset"`
	Version   string           `json:"version"`
}
type editResolved struct {
	view    editMetadataView
	table   sqlservice.EditTable
	columns []sqlservice.EditColumn
	pk      int
}
type editChange struct {
	Op     string             `json:"op"`
	RowRef string             `json:"row_ref,omitempty"`
	Values map[string]*string `json:"values,omitempty"`
}
type editPreviewRequest struct {
	Changes []editChange `json:"changes"`
	Source  string       `json:"source,omitempty"`
}
type editCommand struct {
	sql                   string
	args                  []any
	argColumns            []string // source column for each parameter, including the primary-key predicate
	policySQL, previewSQL string
	op                    string
}
type editPlan struct {
	id, consoleID, resultID, source, previewSQL string
	target, replaySQL                           string
	schemaFingerprint                           string
	transactionRevision                         uint64
	commands                                    []editCommand
	count, updates, inserts, deletes            int
	expires                                     time.Time
	claimed, used                               bool // session.mu: one queued execution and at most one dispatch
}

func editFail(w http.ResponseWriter, err error) { fail(w, 409, "edit_unavailable", err.Error()) }

// A succeeded execution may still be finishing its audit under the console
// lock. Wait briefly for that handoff instead of failing an immediate Save or
// Browse click. A genuinely busy console remains bounded and cancelable.
func (v *Server) editConsole(w http.ResponseWriter, r *http.Request) (*session, *console, context.Context, func()) {
	s := v.auth(w, r, false)
	if s == nil {
		return nil, nil, nil, nil
	}
	c := v.findConsole(w, r, s)
	if c == nil {
		return nil, nil, nil, nil
	}
	return c.lockTableOperation(w, r, s, r.Method != http.MethodDelete)
}

// Status and close use only the logical handle. Wait through cleanup, but
// reject an active or queued execution even before it owns the console lock.
func (c *console) lockTableOperation(w http.ResponseWriter, r *http.Request, s *session, needsConnection bool) (*session, *console, context.Context, func()) {
	if c.browse != nil && !needsConnection {
		s.mu.Lock()
		busy := c.executionConflictLocked(true)
		s.mu.Unlock()
		if busy {
			fail(w, 409, "console_busy", "Wait for the current table operation to finish")
			return nil, nil, nil, nil
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	stop := context.AfterFunc(c.ctx, cancel)
	for !c.mu.TryLock() {
		select {
		case <-ctx.Done():
			stop()
			cancel()
			fail(w, 409, "console_busy", "Wait for the current console operation to finish")
			return nil, nil, nil, nil
		case <-time.After(10 * time.Millisecond):
		}
	}
	if ctx.Err() != nil || s.grant.Check() != nil || c.closed.Load() || c.lost.Load() {
		c.mu.Unlock()
		stop()
		cancel()
		fail(w, 409, "session_unavailable", "Session or console is unavailable")
		return nil, nil, nil, nil
	}
	stop()
	cancel()
	if c.browse != nil && c.conn != nil {
		c.mu.Unlock()
		fail(w, 409, "console_busy", "Wait for the current table operation to finish")
		return nil, nil, nil, nil
	}
	s.grant.SetBusy(true)
	if c.browse != nil && needsConnection {
		checkout, finish := context.WithCancel(r.Context())
		detach := context.AfterFunc(c.ctx, finish)
		err := c.checkoutBrowse(checkout, s, false)
		detach()
		finish()
		if err != nil {
			s.grant.SetBusy(false)
			c.mu.Unlock()
			fail(w, 409, "browse_unavailable", "Could not acquire a table connection")
			return nil, nil, nil, nil
		}
	}
	// Canceling a panel's HTTP request must not cancel a metadata query on
	// the console's physical connection: several drivers close that socket,
	// losing its transaction and session state. Only the lock wait follows
	// the browser request; acquired metadata work finishes within this bound.
	ctx, cancel = context.WithTimeout(c.ctx, 5*time.Second)
	return s, c, ctx, func() {
		cancel()
		if c.browse != nil && c.browse.lease != nil && !c.browse.worker {
			c.releaseBrowse(s, false)
		}
		s.grant.SetBusy(false)
		c.mu.Unlock()
	}
}

func (v *Server) editResult(s *session, c *console, rid string) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.results[rid]
	if r == nil || r.consoleID != c.id {
		return nil, errors.New("Result does not belong to this console")
	}
	if r.editStale {
		return nil, errors.New("This result changed after saving; refresh it before editing again")
	}
	if !r.editSourceBound || len(r.original) != len(r.Rows) || len(r.rowRefs) != len(r.Rows) {
		return nil, errors.New("Refresh this result before editing")
	}
	return r, nil
}

// DELETE and session control can race catalog I/O even with console.mu held.
// Check again at publication, never holding session.mu across database work.
func (s *session) editResultLiveLocked(c *console, r *Result) bool {
	return r != nil && r.consoleID == c.id && s.results[r.ID] == r && !r.editStale && s.readableConsoleLocked(c)
}

func (s *session) editResultLive(c *console, r *Result) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.editResultLiveLocked(c, r)
}

func (p *editPlan) matchesTransaction(c *console) bool {
	tx := c.transaction.Load()
	return tx != nil && tx.State != "unknown" && tx.Revision == p.transactionRevision
}

// resolveResultSource is shared by editing and SQL copying. It proves provenance
// and metadata without imposing the write-back path's single-key restriction.
func (v *Server) resolveResultSource(ctx context.Context, s *session, c *console, r *Result) (*editResolved, error) {
	return v.resolveSource(ctx, s, c, r, false)
}

func (v *Server) resolveSource(ctx context.Context, s *session, c *console, r *Result, publishing bool) (*editResolved, error) {
	mode := "query"
	if r.browse != nil {
		mode = "table"
	}
	x := &editResolved{view: editMetadataView{Mode: mode, RowRefs: []string{}, Version: r.ID}, pk: -1}
	if r.editSourceBound {
		x.view.Columns = make([]editColumnView, len(r.Columns))
		for i, col := range r.Columns {
			x.view.Columns[i] = editColumnView{Index: i, Name: col.Name, DataType: col.DataType, Reason: "This result is read-only"}
		}
	}
	if r.editSourceBound && r.editSourceError != "" {
		return x, errors.New(r.editSourceError)
	}
	if r.editSourceBound && (r.editSource == nil || r.editSource.Table == "" || r.editSource.Schema == "" ||
		r.editDatabase == "" || r.editSource.Database != r.editDatabase) {
		return x, errors.New("The original result source is unavailable; refresh this result")
	}
	d := s.grant.Dialect()
	_, managed := v.provider.(*core.CoreProvider)
	var publishedColumns *sqlservice.EditTable
	if c.browse != nil {
		// A new physical session must match the frozen settings before
		// interpreting values or binds for this result.
		current := c.initialMySQL
		var settings string
		// A ROWNUM wrapper names its projection. Read the physical order
		// again, together with the identity, before publishing this result.
		if publishing && d == dialect.Oracle && managed && !s.grant.HasDataMasking() &&
			!s.grant.Config.OracleSYSDBA && !c.manual && c.manualTx == nil && c.browse.worker &&
			!r.editSourceBound && r.editSource == nil && r.querySource == nil &&
			r.browse != nil && r.browse.plan != nil && r.browse.plan.action == "page" &&
			r.browse.plan.view.Supported && !r.browse.plan.table.View {
			p, l := r.browse.plan, c.browse.lease
			if l == nil || l.conn != c.conn || l.grant != s.grant || !s.browsers.current(l) ||
				c.closed.Load() || c.lost.Load() || r.consoleID != c.id ||
				l.scope != c.currentContext() || l.scope.Database != c.context.Database ||
				p.table.Database != l.scope.Database || p.table.Schema != l.scope.Schema ||
				p.table.Schema != r.browse.Schema || p.table.Table != r.browse.Table ||
				l.settings != "" && l.settings != p.context || s.grant.Check() != nil {
				return x, sourceContextChanged()
			}
			table, facts, err := sqlservice.OracleResultColumns(ctx, c.conn, p.table.Database, p.table.Schema, p.table.Table)
			if err != nil || ctx.Err() != nil || !s.browsers.current(l) || s.grant.Check() != nil {
				return x, sourceContextChanged()
			}
			if !slices.EqualFunc(p.table.Columns, table.Columns, func(a, b sqlservice.EditColumn) bool {
				return a.Name == b.Name && a.DataType == b.DataType && a.Nullable == b.Nullable
			}) {
				return x, sourceContextChanged()
			}
			settings = pageContextJSON(facts)
			publishedColumns = &table
		} else if current != nil {
			settings = current.fingerprint
		} else {
			var err error
			settings, _, err = readQueryPageContext(ctx, c, s.grant.Dialect())
			if err != nil {
				return x, sourceContextChanged()
			}
		}
		if settings == "" || r.editContext() != settings {
			return x, sourceContextChanged()
		}
	}
	source, err := resultSource(ctx, c, d, r)
	if err != nil {
		return x, err
	}
	// A qualified MySQL target survives USE. PostgreSQL checks current_database
	// in the catalog read itself. Oracle's database is the pinned service, not
	// CURRENT_SCHEMA, which cannot redirect an already qualified name.
	scope := sqlservice.Context{Database: source.Database}
	switch {
	case d == dialect.Oracle && managed && !s.grant.HasDataMasking() && !r.editSourceBound && !c.manual &&
		r.browse != nil && r.browse.plan != nil && r.browse.plan.view.Supported && !r.browse.plan.table.View &&
		source.Schema != "" && source.Schema == r.browse.plan.table.Schema && source.Table == r.browse.plan.table.Table &&
		c.context.Database != "" && c.context.Database == r.browse.plan.table.Database:
		// The service is pinned and CURRENT_SCHEMA cannot redirect this
		// qualified browse. Re-read the physical object and columns below.
		scope.Database = c.context.Database
	case d.UsesMySQLSyntax() && source.Schema != "":
		scope.Database = source.Schema
	case r.editSourceBound && source.Schema != "" && source.Database != "" &&
		(d == dialect.PostgreSQL || d == dialect.Oracle && source.Database == c.context.Database):
	default:
		scope, err = liveContext(ctx, c, d)
		if err != nil {
			return x, errors.New("Database context is unavailable")
		}
	}
	var table sqlservice.EditTable
	// A cached-only refresh can still depend on the original full check.
	// Unknown masking providers also keep their original admission boundary.
	refreshNeedsProof := r.querySource != nil && !r.querySource.view.Supported &&
		(r.querySource.context != "" || r.querySource.damengRefreshIdentity != "")
	if publishedColumns != nil {
		table = *publishedColumns
	} else if !r.editSourceBound && managed && !s.grant.HasDataMasking() && d != dialect.ClickHouse &&
		!refreshNeedsProof && (source.Database == "" || source.Database == scope.Database) {
		table, err = sqlservice.LoadResultColumns(ctx, c.conn, d, scope, source.Schema, source.Table)
	} else {
		table, err = loadResultSourceTable(ctx, s, c, r, scope, source)
	}
	if err != nil {
		if c.lost.Load() {
			return x, err
		}
		if errors.Is(err, sqlservice.ErrEditColumnFlagsUnknown) {
			return x, sqlservice.ErrEditColumnFlagsUnknown
		}
		return x, errors.New("This table or its column types do not support safe editing")
	}
	x.table = table
	if r.editSourceBound && !editContextMatches(d, r.editContext(), table) {
		return x, errors.New("Result identity or session settings have changed; refresh the result")
	}
	x.view.Schema = table.Schema
	x.view.Table = table.Table
	if !r.editSourceBound {
		source.Database = table.Database
		source.Schema, source.Table = table.Schema, table.Table
		r.editSource = &source
		r.editDatabase = table.Database
	}
	if source.Star && len(table.Columns) != len(r.Columns) {
		return x, errors.New("Result columns no longer match the table; refresh first")
	}
	if !source.Star && len(source.Columns) != len(r.Columns) {
		return x, errors.New("The source of every result column must be known")
	}
	var byName map[string]*sqlservice.EditColumn
	if !source.Star {
		byName = make(map[string]*sqlservice.EditColumn, len(table.Columns))
		for i := range table.Columns {
			field := &table.Columns[i]
			if byName[field.Name] != nil {
				return x, errors.New("Result column source is ambiguous")
			}
			byName[field.Name] = field
		}
	}
	sourceCounts := make(map[string]int, len(r.Columns))
	x.columns = make([]sqlservice.EditColumn, 0, len(r.Columns))
	for i := range r.Columns {
		var field *sqlservice.EditColumn
		if source.Star {
			field = &table.Columns[i]
		} else {
			name := source.Columns[i].Name
			field = byName[name]
			if field == nil && (d == dialect.SQLServer || d.UsesMySQLSyntax()) {
				for k := range table.Columns {
					if strings.EqualFold(table.Columns[k].Name, name) {
						if field != nil {
							return x, errors.New("Result column source is ambiguous")
						}
						field = &table.Columns[k]
					}
				}
			}
			if field == nil {
				return x, errors.New("Result columns are ambiguous or no longer match the table")
			}
		}
		name := field.Name
		// The returned labels must agree with the proven projection. In
		// particular a stale SELECT * must not follow a changed column order.
		label := name
		if !source.Star {
			label = source.Columns[i].Label
		}
		labelMatches := r.Columns[i].Name == label
		if !labelMatches && (d == dialect.SQLServer || d.UsesMySQLSyntax()) {
			labelMatches = strings.EqualFold(r.Columns[i].Name, label)
		}
		if !labelMatches {
			return x, errors.New("Result column labels no longer match the source; refresh before editing")
		}
		sourceCounts[name]++
		x.columns = append(x.columns, *field)
		if !r.editSourceBound {
			continue
		}
		cv := editColumnView{Index: i, Name: r.Columns[i].Name, DataType: field.DataType, Nullable: field.Nullable, PrimaryKey: field.PrimaryKey, Generated: field.Generated || field.Identity, HasDefault: field.HasDefault, DefaultValue: field.Default}
		cv.Editable = field.Supported && !field.PrimaryKey && !cv.Generated
		cv.Insertable = mode == "table" && field.Supported && !cv.Generated
		switch {
		case field.PrimaryKey:
			cv.Reason = "Primary keys cannot be changed"
		case cv.Generated:
			cv.Reason = "Generated columns are managed by the database"
		case !field.Supported:
			cv.Reason = "This column type is read-only"
		}
		x.view.Columns[i] = cv
		if len(table.PrimaryKey) == 1 && field.Name == table.PrimaryKey[0] {
			x.pk = i
		}
	}
	ambiguousPrimaryKey := false
	for i, field := range x.columns {
		if sourceCounts[field.Name] > 1 {
			if r.editSourceBound {
				x.view.Columns[i].Editable = false
				x.view.Columns[i].Insertable = false
				x.view.Columns[i].Reason = "This source column occurs more than once in the result"
			}
			ambiguousPrimaryKey = ambiguousPrimaryKey || field.PrimaryKey
		}
	}
	if ambiguousPrimaryKey {
		// Keep the complete ordinal mapping available for source masking even
		// when the duplicated key prevents writing or copying this result.
		return x, errors.New("The primary key must occur exactly once in the result")
	}
	if r.editSourceBound && d.UsesMySQLSyntax() {
		// The dictionary describes the permanent table even when this
		// connection resolves its qualified name to a temporary table.
		query, err := mysqlDefinitionSQL(table, d)
		if err != nil || s.grant.Check() != nil || v.provider.Authorize(ctx, s.grant, query) != nil {
			return x, errors.New("The current table definition cannot be verified under the command policy")
		}
		var name, definition string
		if err := c.conn.QueryRowContext(ctx, query).Scan(&name, &definition); err != nil || !table.MatchesMySQLTarget(d, name, definition) {
			return x, errors.New("Cannot verify the current permanent table and key; refresh before editing or copying SQL")
		}
	}
	return x, nil
}

func (r *Result) editContext() string {
	if r.browse != nil && r.browse.plan != nil {
		return r.browse.plan.context
	}
	if r.querySource != nil {
		return r.querySource.context
	}
	return ""
}

// The frozen query context is only a veto. A matching principal cannot
// authorize anything, and switching a default namespace does not retarget
// an already qualified relation.
func editContextMatches(d dialect.ID, snapshot string, table sqlservice.EditTable) bool {
	if snapshot == "" || d != dialect.MySQL && d != dialect.PostgreSQL && d != dialect.Oracle {
		return true
	}
	var settings []string
	if json.Unmarshal([]byte(snapshot), &settings) != nil {
		return false
	}
	switch d {
	case dialect.MySQL:
		return len(settings) == 6 && settings[1] == table.Principal &&
			(len(table.PrimaryKey) == 0 || slices.Equal(settings[2:], table.MySQLSettings[:]))
	case dialect.PostgreSQL:
		return len(settings) == 7 && settings[4] == table.Principal
	case dialect.Oracle:
		return len(settings) >= 6 && settings[2] == table.Principal
	}
	return false
}

func resultSource(ctx context.Context, c *console, d dialect.ID, r *Result) (sqlservice.EditableSource, error) {
	switch {
	case r.editSource != nil:
		return *r.editSource, nil
	case r.browse != nil:
		return sqlservice.EditableSource{Schema: r.browse.Schema, Table: r.browse.Table, Star: true}, nil
	case r.sourceAnalysis != nil && r.sourceAnalysis.SourceCandidate:
		return sqlservice.EditableSourceFromFacts(*r.sourceAnalysis)
	case r.querySource != nil:
		return sqlservice.AnalyzeEditableQuery(d, r.sourceSQL, r.querySource.options)
	default:
		opts, err := liveOptions(ctx, c, d)
		if err != nil {
			return sqlservice.EditableSource{}, errors.New("Database settings are unavailable")
		}
		return sqlservice.AnalyzeEditableQuery(d, r.sourceSQL, opts)
	}
}

// Results retain their qualified source when USE changes the console context.
// SQL Server catalogs are database-local, so inspect the source database under
// the console lock and restore the user's context before returning.
func loadResultSourceTable(ctx context.Context, s *session, c *console, r *Result, scope sqlservice.Context, source sqlservice.EditableSource) (sqlservice.EditTable, error) {
	d := s.grant.Dialect()
	database := source.Database
	if r.editSourceBound {
		database = r.editDatabase
	}
	if d != dialect.SQLServer || database == "" || database == scope.Database {
		return sqlservice.LoadCopyTable(ctx, c.conn, d, scope, source.Schema, source.Table)
	}
	current := scope.Database
	var table sqlservice.EditTable
	_, err := c.conn.ExecContext(ctx, "USE "+quoteDatabaseIdentifier(database, d))
	if err == nil {
		scope.Database = database
		table, err = sqlservice.LoadCopyTable(ctx, c.conn, d, scope, source.Schema, source.Table)
	}
	// Even a failed USE may have reached the server before cancellation or a
	// lost response. Restore after every attempt, or discard the connection.
	restore, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, restoreErr := c.conn.ExecContext(restore, "USE "+quoteDatabaseIdentifier(current, d)); restoreErr != nil {
		invalidateEditConnection(s, c)
		return sqlservice.EditTable{}, errors.New("Database context could not be restored; reconnect before editing")
	}
	return table, err
}

func (v *Server) resolveEdit(ctx context.Context, s *session, c *console, r *Result) (*editResolved, error) {
	x, err := v.resolveResultSource(ctx, s, c, r)
	if err != nil {
		return x, err
	}
	if len(x.table.PrimaryKey) != 1 {
		return x, errors.New("Editing requires exactly one primary-key column")
	}
	if x.pk < 0 || !x.columns[x.pk].Supported {
		return x, errors.New("The result must contain the complete supported primary key")
	}
	if (c.manual || c.browse != nil) && !x.table.Transactional {
		return x, errors.New("Editing in this console requires a transactional table")
	}
	d := s.grant.Dialect()
	if d.UsesMySQLSyntax() && editBaseType(x.columns[x.pk].DataType) == "TIMESTAMP" &&
		(d != dialect.MySQL || r.editContext() == "") {
		return x, errors.New("Editing a timestamp key requires its original database time zone")
	}
	x.view.Supported = true
	return x, nil
}
func (v *Server) editMetadata(w http.ResponseWriter, r *http.Request) {
	s, c, ctx, done := v.editConsole(w, r)
	if s == nil {
		return
	}
	defer done()
	if v.auditCatalog(ctx, s, c, "edit-metadata") != nil {
		fail(w, 503, "audit_persistence_failed", "Edit metadata could not be audited")
		return
	}
	result, err := v.editResult(s, c, r.PathValue("rid"))
	if err != nil {
		editFail(w, err)
		return
	}
	x, err := v.resolveEdit(ctx, s, c, result)
	if x == nil {
		editFail(w, err)
		return
	}
	if err != nil {
		x.view.Reason = err.Error()
		for i := range x.view.Columns {
			x.view.Columns[i].Editable, x.view.Columns[i].Insertable = false, false
		}
	}
	offset := positiveInt(r.URL.Query().Get("offset"), 0, len(result.Rows))
	limit := positiveInt(r.URL.Query().Get("limit"), 200, 1000)
	if limit == 0 {
		limit = 200
	}
	x.view.Offset = offset
	if x.view.Supported {
		if ctx.Err() != nil || r.Context().Err() != nil || !s.editResultLive(c, result) {
			editFail(w, errors.New("Edit metadata is no longer available; refresh the result"))
			return
		}
		// The console lock also serializes preview and append. Preserve any
		// previously issued handles when the requested ranges overlap.
		refs := result.rowRefs[offset:min(offset+limit, len(result.Rows))]
		for i := range refs {
			if refs[i] == "" {
				refs[i] = newID("row_")
			}
		}
		x.view.RowRefs = append([]string{}, refs...)
	}
	if ctx.Err() != nil || r.Context().Err() != nil || !s.editResultLive(c, result) {
		editFail(w, errors.New("Edit metadata is no longer available; refresh the result"))
		return
	}
	writeJSON(w, 200, x.view)
}
func (v *Server) previewEdits(w http.ResponseWriter, r *http.Request) {
	var req editPreviewRequest
	if !decode(w, r, &req) {
		return
	}
	s, c, ctx, done := v.editConsole(w, r)
	if s == nil {
		return
	}
	defer done()
	switch req.Source {
	case "":
		req.Source = "grid"
	case "grid", "csv":
	default:
		fail(w, 400, "invalid_source", "Unsupported edit source")
		return
	}
	if req.Source == "csv" && !s.grant.Permissions.Upload {
		fail(w, 403, "upload_permission_denied", "CSV import is not permitted")
		return
	}
	if v.auditCatalog(ctx, s, c, "edit-preview") != nil {
		fail(w, 503, "audit_persistence_failed", "Edit preview could not be audited")
		return
	}
	result, err := v.editResult(s, c, r.PathValue("rid"))
	if err != nil {
		editFail(w, err)
		return
	}
	x, err := v.resolveEdit(ctx, s, c, result)
	if err != nil {
		editFail(w, err)
		return
	}
	p, err := v.buildEditPlan(s.grant, c.id, result, x, req)
	if err != nil {
		fail(w, 400, "invalid_changes", err.Error())
		return
	}
	s.mu.Lock()
	tx := c.transaction.Load()
	if ctx.Err() != nil || r.Context().Err() != nil || tx == nil || tx.State == "unknown" || !s.editResultLiveLocked(c, result) ||
		(p.source == "csv" && !s.grant.Permissions.Upload) {
		s.mu.Unlock()
		editFail(w, errors.New("Edit preview is no longer available; refresh the result"))
		return
	}
	p.transactionRevision = tx.Revision
	if s.editPlans == nil {
		s.editPlans = map[string]*editPlan{}
	}
	for id, old := range s.editPlans {
		if time.Now().After(old.expires) {
			delete(s.editPlans, id)
		}
	}
	if len(s.editPlans) >= 32 {
		s.mu.Unlock()
		fail(w, 429, "edit_plan_limit", "Too many edit previews; wait for existing previews to expire")
		return
	}
	s.editPlans[p.id] = p
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"plan_id": p.id, "sql": p.previewSQL, "change_count": p.count, "update_count": p.updates, "insert_count": p.inserts, "delete_count": p.deletes, "expires_at": p.expires})
}
func (v *Server) applyEdits(w http.ResponseWriter, r *http.Request) {
	s := v.auth(w, r, false)
	if s == nil {
		return
	}
	var req struct {
		RequestID       string `json:"request_id"`
		SubmitReview    bool   `json:"submit_review"`
		ConfirmWarnings bool   `json:"confirm_warnings"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.RequestID == "" {
		req.RequestID = r.Header.Get("Idempotency-Key")
	}
	if len(req.RequestID) < 1 || len(req.RequestID) > 128 {
		fail(w, 400, "request_id_required", "A stable request_id is required")
		return
	}
	s.mu.Lock()
	c := s.consoles[r.PathValue("cid")]
	if s.closed || s.ctx.Err() != nil || s.grant.Check() != nil {
		s.mu.Unlock()
		fail(w, 409, "session_unavailable", "Session is unavailable")
		return
	}
	if c == nil {
		s.mu.Unlock()
		fail(w, 404, "not_found", "Console not found")
		return
	}
	// A lost commit reply retires the connection, not its request receipt.
	if old := c.requests[req.RequestID]; old != nil && !c.closed.Load() {
		s.mu.Unlock()
		if old.edit == nil || old.edit.id != r.PathValue("pid") || old.submitReview != req.SubmitReview || old.confirmWarnings != req.ConfirmWarnings {
			fail(w, 409, "idempotency_conflict", "Request ID belongs to another operation")
			return
		}
		writeJSON(w, 202, old.snapshot())
		return
	}
	if c.closed.Load() || c.lost.Load() {
		s.mu.Unlock()
		fail(w, 409, "connection_lost", "Open a new console; the previous connection state cannot be restored")
		return
	}
	p := s.editPlans[r.PathValue("pid")]
	if p == nil || p.consoleID != c.id {
		s.mu.Unlock()
		fail(w, 404, "not_found", "Edit preview not found")
		return
	}
	if p.source == "csv" && !s.grant.Permissions.Upload {
		s.mu.Unlock()
		fail(w, 403, "upload_permission_denied", "CSV import is not permitted")
		return
	}
	if p.claimed || p.used || time.Now().After(p.expires) || !p.matchesTransaction(c) || !s.editResultLiveLocked(c, s.results[p.resultID]) {
		s.mu.Unlock()
		fail(w, 409, "edit_plan_expired", "Preview was used or is no longer valid; refresh and create a new preview")
		return
	}
	if c.executionConflictLocked(c.browse != nil) {
		s.mu.Unlock()
		fail(w, 409, "console_busy", "Wait for the current console operation to finish")
		return
	}
	if s.activeExecutionCountLocked() >= 256 {
		s.mu.Unlock()
		fail(w, 429, "execution_limit", "Too many active executions; wait for pending work to finish")
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	e := &execution{exclusive: c.browse != nil, edit: p, sql: p.previewSQL, ctx: ctx, cancel: cancel, cancelDone: make(chan struct{}), submitReview: req.SubmitReview, confirmWarnings: req.ConfirmWarnings, view: ExecutionView{ID: newID("exe_"), ConsoleID: c.id, Status: "queued", ResultIDs: []string{}, StatementResults: []StatementResult{}, AuditStatus: "pending", Edit: &EditOutcome{PlanID: p.id, Outcome: "pending"}}}
	if c.browse != nil {
		e.view.RequestID = req.RequestID
	}
	e.startDeadline(s, v.opts.QueryTimeout)
	select {
	case c.queue <- e:
		p.claimed = true
		s.executions[e.view.ID] = e
		c.requests[req.RequestID] = e
	default:
		s.mu.Unlock()
		cancel()
		e.stopDeadline()
		fail(w, 429, "queue_full", "Console queue is full")
		return
	}
	s.mu.Unlock()
	s.grant.Touch()
	s.emit("execution.updated", e.snapshot())
	writeJSON(w, 202, e.snapshot())
}

// SHOW CREATE TABLE cannot bind identifiers. Only a resolved, qualified
// MySQL-family table can supply the two independently quoted names.
func mysqlDefinitionSQL(table sqlservice.EditTable, d dialect.ID) (string, error) {
	if !d.UsesMySQLSyntax() || table.Schema == "" || table.Table == "" ||
		!validIdentifier(table.Schema) || !validIdentifier(table.Table) {
		return "", errors.New("invalid qualified table name")
	}
	return "SHOW CREATE TABLE " + editQualifiedTable(table, d), nil
}

func editQualified(schema, table string, d dialect.ID) string {
	if schema == "" {
		return quoteDatabaseIdentifier(table, d)
	}
	return quoteDatabaseIdentifier(schema, d) + "." + quoteDatabaseIdentifier(table, d)
}
func editQualifiedTable(table sqlservice.EditTable, d dialect.ID) string {
	target := editQualified(table.Schema, table.Table, d)
	if d == dialect.SQLServer && table.Database != "" {
		return quoteDatabaseIdentifier(table.Database, d) + "." + target
	}
	return target
}

func editPlaceholder(d dialect.ID, n int) string {
	switch d {
	case dialect.PostgreSQL:
		return fmt.Sprintf("$%d", n)
	case dialect.SQLServer:
		return fmt.Sprintf("@p%d", n)
	case dialect.Oracle, dialect.Dameng:
		return fmt.Sprintf(":%d", n)
	default:
		return "?"
	}
}
func editError(code, message string) *APIError { return &APIError{Code: code, Message: message} }
func editMaskSQL(d dialect.ID, value any, masked bool) string {
	if masked {
		return "'[MASKED]'"
	}
	if value == nil {
		return "NULL"
	}
	text := fmt.Sprint(value)
	if d.UsesMySQLSyntax() {
		text = strings.ReplaceAll(text, "\\", "\\\\")
	}
	prefix := ""
	if d == dialect.SQLServer {
		prefix = "N"
	}
	return prefix + "'" + strings.ReplaceAll(text, "'", "''") + "'"
}

func editSchemaFingerprint(x *editResolved) string {
	data, _ := json.Marshal(struct {
		ObjectID, Principal, Engine string
		MySQLSettings               [4]string
		Table                       sqlservice.EditTable
		Columns                     []sqlservice.EditColumn
	}{x.table.ObjectID, x.table.Principal, x.table.Engine, x.table.MySQLSettings, x.table, x.columns})
	return string(data)
}

// Freeze qualified provenance before the worker releases its physical
// connection. A later USE/search_path change cannot retarget cached result rows.
func (v *Server) bindResultEditSource(s *session, e *execution, results []*Result, projection *resultProjection) {
	s.mu.Lock()
	c := s.consoles[e.view.ConsoleID]
	s.mu.Unlock()
	for _, result := range results {
		if c == nil || len(results) != 1 {
			result.editSourceBound = true
			result.editSourceError = "Multiple-result statements cannot be edited"
			continue
		}
		d := s.grant.Dialect()
		if bindProjection(d, result, projection) {
			result.editSourceBound = true
			continue
		}
		ctx, cancel := sqlservice.MetadataContext(e.ctx, d)
		resolved, err := v.resolveSource(ctx, s, c, result, true)
		cancel()
		if resolved != nil && len(resolved.columns) == len(result.Columns) {
			v.applyEditSourceMask(s, result, resolved.columns)
		}
		result.editSourceBound = true
		if err != nil {
			result.editSourceError = err.Error()
		}
	}
}

// Freeze the verified namespace under the execution lock. Actual editing
// and SQL copying still require live privileges, column flags and keys.
func bindProjection(d dialect.ID, r *Result, projection *resultProjection) bool {
	if len(r.Columns) == 0 {
		return false
	}
	var source sqlservice.EditableSource
	if r.browse != nil {
		p := r.browse.plan
		// Older paging wrappers project a saved list of named columns. Only
		// a fresh star expansion can attest to the current physical order.
		if p == nil || p.table.View || p.view.Supported && browsePageProjectsColumns(d) {
			return false
		}
		if !slices.EqualFunc(r.Columns, p.table.Columns, func(col Column, field sqlservice.EditColumn) bool {
			return col.Name == field.Name
		}) {
			return false
		}
		source = sqlservice.EditableSource{Database: p.table.Database, Schema: p.table.Schema, Table: p.table.Table, Star: true}
	} else {
		if projection == nil || !projection.matches(r.Columns) {
			return false
		}
		source = projection.source
	}
	if source.Database == "" || source.Schema == "" || source.Table == "" {
		return false
	}
	r.editSource, r.editDatabase = &source, source.Database
	return true
}

func (p *resultProjection) matches(columns []Column) bool {
	if p.source.Star {
		return slices.EqualFunc(columns, p.columns, func(col Column, name string) bool { return col.Name == name })
	}
	if len(p.source.Columns) != len(columns) || len(columns) > len(p.columns) {
		return false
	}
	visible := make(map[string]bool, len(p.columns))
	for _, name := range p.columns {
		if name == "" || visible[name] {
			return false
		}
		visible[name] = true
	}
	for i, field := range p.source.Columns {
		if field.Name != field.Label || columns[i].Name != field.Name || !visible[field.Name] {
			return false
		}
		delete(visible, field.Name)
	}
	return true
}

// Initial row reading masks conservatively when an alias has no proven origin.
// A validated single-table mapping permits applying the precise source policy,
// including restoring unprotected values without revealing protected PKs.
func (v *Server) applyEditSourceMask(s *session, result *Result, columns []sqlservice.EditColumn) {
	memory := 0
	for row := range result.Rows {
		for col, field := range columns {
			value, masked := v.provider.Mask(s.grant, field.Name, result.Columns[col].Name, result.original[row][col])
			result.Rows[row][col], result.masked[row][col] = value, masked
			if masked {
				encoded, _ := json.Marshal(result.original[row][col])
				memory += len(encoded)
			}
		}
		encoded, _ := json.Marshal(result.Rows[row])
		memory += len(encoded)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resultBytes -= result.memoryBytes
	if v.opts.MaxResultBytes > 0 && s.resultBytes+memory > v.opts.MaxResultBytes {
		result.memoryBytes = 0
		result.Rows = [][]any{}
		result.original = nil
		result.masked = nil
		result.copyLossy = nil
		result.rowRefs = nil
		result.TotalRows = 0
		result.Truncated = true
		if result.Browse != nil && result.Browse.Supported {
			result.Browse.HasMore = nil
		}
		return
	}
	result.memoryBytes = memory
	s.resultBytes += memory
}
