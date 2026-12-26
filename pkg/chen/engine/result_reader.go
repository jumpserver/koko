package engine

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
)

// collectResults owns the statement cursor. The caller receives private,
// fully bound results only after the cursor closes and the original session
// context has been restored. It still owns auditing and publication.
func (v *Server) collectResults(s *session, e *execution, rows *sql.Rows, projection *resultProjection) ([]*Result, error) {
	collected, err := v.readResultSets(s, e, rows)
	// A pending interrupt must finish before metadata reads on this connection.
	if e.cancelRequested.Load() {
		e.finishDatabaseWork()
	}
	if err == nil {
		bindObjectCursors(s, e, collected)
		if e.resultSQL != "" {
			v.bindResultEditSource(s, e, collected, projection)
		}
	}
	e.finishDatabaseWork()
	if err == nil {
		err = e.restoreSourceReadContext()
	}
	if err != nil {
		s.discardResults(collected)
		return nil, err
	}
	recordResultReplay(e, collected, s.grant)
	return collected, nil
}

// discardResults releases private reservations. Published results are owned
// by the session and must instead be released through releaseResultLocked.
func (s *session) discardResults(results []*Result) {
	if len(results) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, result := range results {
		s.resultBytes -= result.memoryBytes
	}
}

func (v *Server) readResultSets(s *session, e *execution, rows *sql.Rows) (collected []*Result, err error) {
	defer func() {
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
	}()
	var browse *browsePlan
	if e.browse != nil {
		browse = e.browse.plan
	}
	// Reuse the bounded row reader without publishing a table-browse identity.
	if e.queryPage != nil && e.queryPage.action == "page" {
		browse = &browsePlan{view: BrowsePage{Supported: true, PageSize: e.queryPage.view.PageSize}}
	}
	for {
		result, err := v.readRowsWithMask(s, rows, func(labels []string) []string {
			return e.resultMaskColumns(s.grant.Dialect(), labels)
		}, browse)
		if err != nil {
			return collected, err
		}
		if (e.consoleMode || e.objectPlan != nil) && len(result.Columns) == 0 {
			// QueryContext is also used for opaque commands that return no row
			// set. Do not invent an empty table or an unknown affected-row count.
			if !rows.NextResultSet() {
				return collected, rows.Err()
			}
			continue
		}
		e.describeResult(result)
		collected = append(collected, result)
		if !rows.NextResultSet() {
			return collected, rows.Err()
		}
		if e.objectPlan != nil && len(collected) >= 32 {
			v.update(s, e, func(view *ExecutionView) { view.ObjectPlan.ResultsTruncated = true })
			return collected, nil
		}
	}
}

// Generated page windows retain the user's original SQL and source. Routine
// result sets carry an explicit role and cannot become editable tables.
func (e *execution) describeResult(result *Result) {
	result.consoleID, result.sourceSQL, result.browse = e.view.ConsoleID, e.resultSQL, e.browse
	result.sourceAnalysis = e.resultAnalysis
	result.querySource = e.querySource
	if e.queryPage != nil {
		p := *e.queryPage
		if result.Browse != nil {
			p.view.HasMore = result.Browse.HasMore
		}
		result.querySource = &p
		result.sourceSQL = p.original
		// The page wrapper only selects a window of the original projection.
		// Resolve and freeze that original source before publishing rows, using
		// the same column, primary-key and masking checks as the initial query.
		result.sourceAnalysis = nil
		result.Browse = nil
	}
	if e.objectPlan != nil {
		result.objectRole = e.objectPlan.commands.Steps[e.objectStep].ResultRole
		result.editSourceBound = true
		result.editSourceError = "Routine results are read-only"
	}
	result.SourceSQL = result.sourceSQL
	if result.querySource != nil {
		view := result.querySource.view
		result.QueryPage = &view
	}
}

func (v *Server) readRows(s *session, rows *sql.Rows) (*Result, error) {
	return v.readRowsWithMask(s, rows, func(labels []string) []string { return labels }, nil)
}

func (v *Server) readRowsWithMask(s *session, rows *sql.Rows, maskColumns func([]string) []string, plan *browsePlan) (*Result, error) {
	reserved := 0
	complete := false
	defer func() {
		if !complete && reserved > 0 {
			s.mu.Lock()
			s.resultBytes -= reserved
			s.mu.Unlock()
		}
	}()
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	result := &Result{ID: newID("res_"), Columns: []Column{}, Rows: [][]any{}}
	limit := v.opts.MaxRows
	if plan != nil {
		view := plan.view
		if view.Supported {
			limit = view.PageSize
			if plan.fetchSize > 0 {
				limit = plan.fetchSize
			}
			more := false
			view.HasMore = &more
		}
		result.Browse = &view
	}
	labels := make([]string, len(types))
	for i, column := range types {
		result.Columns = append(result.Columns, Column{column.Name(), column.DatabaseTypeName()})
		labels[i] = column.Name()
	}
	var sources []string
	if maskColumns != nil {
		sources = maskColumns(labels)
	} else {
		sources = make([]string, len(types))
	}
	// Scan overwrites these destinations on each call. Only the materialized
	// values below outlive the current row.
	d := s.grant.Dialect()
	width := len(types)
	raw, targets := make([]any, width), make([]any, width)
	for i := range raw {
		targets[i] = &raw[i]
	}
	for rows.Next() {
		if result.Browse != nil && result.Browse.Supported && len(result.Rows) >= limit {
			more := true
			result.Browse.HasMore = &more
			break
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		// Bound both capacities so edits to the display cannot overwrite the
		// originals, even when a consumer appends to its slice.
		cells, flags := make([]any, 2*width), make([]bool, 2*width)
		display, original := cells[:width:width], cells[width:]
		masked, copyLossy := flags[:width:width], flags[width:]
		for i := range raw {
			if data, ok := raw[i].([]byte); ok && data != nil && !binaryResultType(result.Columns[i].DataType) && !validTextBytes(data) {
				copyLossy[i] = true
			}
			original[i], err = materializeValue(raw[i], result.Columns[i].DataType, v.opts.MaxResultBytes, d)
			if err != nil {
				return nil, err
			}
		}
		extra := 0
		for i := range original {
			display[i], masked[i] = v.provider.Mask(s.grant, sources[i], labels[i], original[i])
			if masked[i] {
				b, encodeErr := json.Marshal(original[i])
				if encodeErr != nil {
					return nil, encodeErr
				}
				extra += len(b)
			}
		}
		encoded, err := json.Marshal(display)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		space := v.opts.MaxResultBytes <= 0 || s.resultBytes+len(encoded)+extra <= v.opts.MaxResultBytes
		if len(result.Rows) < limit && space {
			s.resultBytes += len(encoded) + extra
			reserved += len(encoded) + extra
		}
		s.mu.Unlock()
		if len(result.Rows) >= limit || !space {
			if result.Browse != nil && result.Browse.Supported {
				result.Browse.HasMore = nil
			}
			result.Truncated = true
			break
		}
		result.Rows = append(result.Rows, display)
		result.original = append(result.original, original)
		result.masked = append(result.masked, masked)
		result.copyLossy = append(result.copyLossy, copyLossy)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if result.Browse != nil && result.Browse.Supported {
		if result.Truncated {
			result.Browse.LimitReached = "bytes"
		} else if len(result.Rows) >= v.opts.MaxRows && result.Browse.HasMore != nil && *result.Browse.HasMore {
			result.Browse.LimitReached = "rows"
		}
	}
	result.TotalRows = len(result.Rows)
	// Keep positions aligned across continuous browse batches. Only a
	// successful edit metadata request needs opaque handles for its range.
	result.rowRefs = make([]string, result.TotalRows)
	result.memoryBytes = reserved
	complete = true
	return result, nil
}

func binaryResultType(dbType string) bool {
	dbType = strings.ToUpper(dbType)
	return strings.Contains(dbType, "BLOB") || strings.Contains(dbType, "BINARY") || dbType == "BYTEA" || dbType == "RAW" || dbType == "LONG RAW" || dbType == "IMAGE"
}

func normalizeValue(value any, dbType string) any {
	dbType = strings.ToUpper(dbType)
	switch x := value.(type) {
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case []byte:
		if x == nil {
			return nil
		}
		if binaryResultType(dbType) || !validTextBytes(x) {
			return "0x" + hex.EncodeToString(x)
		}
		return string(x)
	case time.Time:
		switch dbType {
		case "DATE":
			return x.Format("2006-01-02")
		case "DATETIME", "TIMESTAMP":
			return x.Format("2006-01-02 15:04:05.999999999")
		default:
			return x.Format(time.RFC3339Nano)
		}
	case float64:
		if math.IsNaN(x) {
			return "NaN"
		}
		if math.IsInf(x, 1) {
			return "Infinity"
		}
		if math.IsInf(x, -1) {
			return "-Infinity"
		}
		return x
	default:
		return normalizeComposite(value, dbType)
	}
}
