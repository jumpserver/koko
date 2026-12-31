package engine

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

// statementReceipt is private to the worker. Store references to protected
// pages, preserving the order of DML counts and result sets in mixed scripts.
type statementReceipt struct {
	rows       []*Result
	statements []StatementResult
	prefix     *Result // only for an append which shares the existing result ID
}

func rowStatement(result *Result) StatementResult {
	return StatementResult{ResultID: result.ID, SourceSQL: result.SourceSQL, ResultRole: result.objectRole}
}

func (r *statementReceipt) add(rows []*Result) {
	r.rows = append(r.rows, rows...)
	for _, result := range rows {
		r.statements = append(r.statements, rowStatement(result))
	}
}

// Object recovery also needs the current step's receipt before Record.
// Never insert those provisional IDs into an SSE or HTTP snapshot.
func (r statementReceipt) snapshot(e *execution, pending []*Result) ExecutionView {
	view := e.snapshot()
	if len(r.rows)+len(pending) == 0 {
		return view
	}
	view.StatementResults = append(view.StatementResults[:0], r.statements...)
	for _, result := range r.rows {
		view.ResultIDs = append(view.ResultIDs, result.ID)
	}
	for _, result := range pending {
		view.ResultIDs = append(view.ResultIDs, result.ID)
		view.StatementResults = append(view.StatementResults, rowStatement(result))
	}
	return view
}

// Persist the final receipt before advertising that the audit was recorded.
// A later SQL error can preserve earlier completed statements. An audit
// failure must not disclose their pages or rewrite a transaction outcome.
func (v *Server) finishReceipt(s *session, c *console, e *execution, status string, completed statementReceipt) {
	view := completed.snapshot(e, nil)
	end := time.Now()
	view.AuditStatus, view.FinishedAt = status, &end
	view.Revision++
	if v.journalSnapshot(s, e, "finished", view) != nil {
		status = "failed"
	}
	s.mu.Lock()
	publish := len(completed.rows) > 0 && status == "recorded" && s.readableConsoleLocked(c)
	if previous := completed.prefix; previous != nil {
		// Releasing the prefix during audit must not resurrect the result.
		publish = publish && view.Status == "succeeded" && s.results[previous.ID] == previous && !previous.editStale
	}
	e.mu.Lock()
	for _, result := range completed.rows {
		if publish {
			s.results[result.ID] = result
		} else {
			reserved := result.memoryBytes
			if completed.prefix != nil {
				reserved -= completed.prefix.memoryBytes
			}
			s.resultBytes -= reserved
		}
	}
	if publish {
		e.view.ResultIDs, e.view.StatementResults = view.ResultIDs, view.StatementResults
		// Use the existing protected page. A pending confirmation, partial
		// script or failed journal must never qualify as an inline browse.
		if c.browse != nil && e.browse != nil && e.browse.plan != nil && e.browse.plan.action == "page" &&
			len(completed.rows) == 1 && view.Status == "succeeded" && view.Review == nil &&
			view.Confirmation == nil && len(e.confirmationDecisions) == 0 && !c.manual {
			page := completed.rows[0].Browse
			e.inlineReady = page != nil && page.Supported && !page.RequiresReexecution && page.Offset == 0
		}
	}
	e.view.AuditStatus, e.view.FinishedAt = status, &end
	e.view.Revision++
	e.mu.Unlock()
	s.mu.Unlock()
	e.emitUpdate(s)
}

// publishRead is the last step of a completed, audited single SELECT. Keep the
// receipt private during disk I/O. A concurrent cancellation, lock or close
// must still win before either the result IDs or their data become visible.
func (v *Server) publishRead(s *session, c *console, e *execution, results []*Result) *APIError {
	view := e.snapshot()
	if e.cancelRequested.Load() || e.ctx.Err() != nil {
		return &APIError{"query_canceled", "Query cancellation requested"}
	}
	end := time.Now()
	view.Status, view.AuditStatus, view.FinishedAt = "succeeded", "recorded", &end
	view.Revision++
	for _, result := range results {
		view.ResultIDs = append(view.ResultIDs, result.ID)
		view.StatementResults = append(view.StatementResults, rowStatement(result))
	}
	if err := v.journalSnapshot(s, e, "finished", view); err != nil {
		return &APIError{"audit_persistence_failed", "The query completed but its receipt could not be persisted"}
	}

	s.mu.Lock()
	if !s.readableConsoleLocked(c) {
		s.mu.Unlock()
		return &APIError{"session_unavailable", "Session or console is unavailable"}
	}
	e.mu.Lock()
	if e.cancelRequested.Load() || e.ctx.Err() != nil {
		e.mu.Unlock()
		s.mu.Unlock()
		return &APIError{"query_canceled", "Query cancellation requested"}
	}
	for _, result := range results {
		s.results[result.ID] = result
	}
	e.view.Status, e.view.AuditStatus, e.view.FinishedAt = view.Status, view.AuditStatus, view.FinishedAt
	e.view.ResultIDs, e.view.StatementResults = view.ResultIDs, view.StatementResults
	e.view.Revision = view.Revision
	// A top-level SELECT alone does not exclude nested writes, locking
	// clauses or server-resolved functions. Only inline a proven read.
	e.inlineReady = view.RequestID != "" && len(results) == 1 && !c.manual && view.Review == nil &&
		len(e.confirmationDecisions) == 0 && results[0].querySource != nil &&
		results[0].querySource.view.Supported && !results[0].querySource.view.RequiresReexecution
	e.mu.Unlock()
	s.mu.Unlock()
	s.emit("execution.updated", view)
	return nil
}

func (s *session) readableConsoleLocked(c *console) bool {
	return !s.closed && s.ctx.Err() == nil && s.consoles[c.id] == c && !c.closed.Load() && !c.lost.Load() && c.ctx.Err() == nil && s.grant.Check() == nil
}

type firstPageRequest struct {
	limit        int
	wait         time.Duration
	disconnected <-chan struct{}
	handoff      func() // only for a newly admitted logical table
}

func requestedFirstPage(r *http.Request) *firstPageRequest {
	q := r.URL.Query()
	limit, err := strconv.Atoi(q.Get("first_page"))
	if err != nil || limit < 1 || limit > 1000 || len(q["first_page"]) != 1 {
		return nil
	}
	ms, err := strconv.Atoi(q.Get("wait_ms"))
	if err != nil || ms < 1 || ms > 600 || len(q["wait_ms"]) != 1 {
		return nil
	}
	return &firstPageRequest{limit: limit, wait: time.Duration(ms) * time.Millisecond, disconnected: r.Context().Done()}
}

const maxFirstPageBytes = 64 << 10

// The worker is owned by the console, never by the HTTP request. Its context
// closes on exit and also on cancellation, so a wake-up alone proves nothing.
func (p *firstPageRequest) respond(w http.ResponseWriter, s *session, c *console, e *execution) bool {
	if p.handoff != nil {
		p.handoff()
	}
	timer := time.NewTimer(p.wait)
	defer timer.Stop()
	select {
	case <-p.disconnected:
		return true
	case <-timer.C:
		return false
	case <-e.ctx.Done():
	}
	e.mu.RLock()
	ready := e.inlineReady
	e.mu.RUnlock()
	if !ready {
		return false
	}
	view := e.snapshot()
	if view.Status != "succeeded" || view.AuditStatus != "recorded" || view.FinishedAt == nil || len(view.ResultIDs) != 1 {
		return false
	}
	s.mu.Lock()
	result := s.results[view.ResultIDs[0]]
	if result == nil || result.consoleID != c.id || !s.readableConsoleLocked(c) || result.memoryBytes > maxFirstPageBytes || len(result.SourceSQL) > maxFirstPageBytes {
		s.mu.Unlock()
		return false
	}
	page := result.page(0, p.limit)
	s.mu.Unlock()
	data, err := json.Marshal(page)
	if err != nil || len(data) > maxFirstPageBytes {
		return false
	}
	s.mu.Lock()
	valid := s.results[page.ID] == result && s.readableConsoleLocked(c)
	s.mu.Unlock()
	if !valid {
		return false
	}
	writeJSON(w, http.StatusOK, struct {
		ExecutionView
		FirstPage json.RawMessage `json:"first_page"`
	}{view, data})
	return true
}
