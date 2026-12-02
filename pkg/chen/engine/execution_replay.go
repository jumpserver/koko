package engine

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jumpserver/koko/pkg/chen/core"
	"github.com/mattn/go-runewidth"
)

const (
	replayTableWidth  = 100
	replayMaxColumns  = 6
	replayMaxRows     = 8
	replayMaxSets     = 3
	replayColumnWidth = 48
)

// Use the published, masked cells only. The original values retained for edits
// are deliberately unavailable to this formatter.
func appendResultReplay(e *execution, result *Result, grant *core.Grant) {
	e.auditRows += len(result.Rows)
	e.replayResultSets++
	if e.replayResultSets > replayMaxSets {
		if e.replayResultSets == replayMaxSets+1 {
			e.replayOutput += "\n\nAdditional result sets omitted from replay."
		}
		return
	}

	var table strings.Builder
	fmt.Fprintf(&table, "Result set %d\n", e.replayResultSets)
	cols := min(len(result.Columns), replayMaxColumns)
	rows := min(len(result.Rows), replayMaxRows)
	widths := make([]int, cols)
	cells := make([][]string, rows+1)
	shortened := false
	for r := range cells {
		cells[r] = make([]string, cols)
		for c := range widths {
			var value any
			if r == 0 {
				value = result.Columns[c].Name
			} else if c < len(result.Rows[r-1]) {
				value = result.Rows[r-1][c]
			}
			text, abbreviated := replayCell(value, grant)
			cells[r][c] = text
			shortened = shortened || abbreviated
			widths[c] = max(widths[c], min(replayColumnWidth, runewidth.StringWidth(text)))
		}
	}
	// Leave compact columns at their natural width, sharing the remaining
	// space among the widest ones. Borders and padding occupy 3*n+1 cells.
	total := 3*cols + 1
	for _, width := range widths {
		total += width
	}
	for total > replayTableWidth {
		widest := 0
		for i, width := range widths {
			if width > widths[widest] {
				widest = i
			}
		}
		widths[widest]--
		total--
	}
	if cols > 0 {
		var rule strings.Builder
		rule.WriteByte('+')
		for _, width := range widths {
			rule.WriteString(strings.Repeat("-", width+2))
			rule.WriteByte('+')
		}
		rule.WriteByte('\n')
		table.WriteString(rule.String())
		for r, row := range cells {
			table.WriteByte('|')
			for c, text := range row {
				fit := runewidth.Truncate(text, widths[c], "…")
				shortened = shortened || fit != text
				table.WriteByte(' ')
				table.WriteString(fit)
				table.WriteString(strings.Repeat(" ", widths[c]-runewidth.StringWidth(fit)))
				table.WriteString(" |")
			}
			table.WriteByte('\n')
			if r == 0 || r == len(cells)-1 {
				table.WriteString(rule.String())
			}
		}
	}
	fmt.Fprintf(&table, "Rows: %d", len(result.Rows))
	if rows < len(result.Rows) {
		fmt.Fprintf(&table, " (%d omitted)", len(result.Rows)-rows)
	}
	if cols < len(result.Columns) {
		fmt.Fprintf(&table, "  Columns: %d (%d omitted)", len(result.Columns), len(result.Columns)-cols)
	}
	if shortened {
		table.WriteString("\nSome fields were shortened or omitted.")
	}
	if result.Truncated {
		table.WriteString("\nResult limited by the query row or byte limit.")
	}
	if e.replayOutput != "" {
		e.replayOutput += "\n\n"
	}
	e.replayOutput += table.String()
}

// Bound work before formatting a potentially large driver value. Redacting the
// complete displayed field before shortening avoids exposing part of a secret.
func replayCell(value any, grant *core.Grant) (string, bool) {
	const maxSourceBytes = 4096
	const maxDisplayBytes = 192 // display width alone does not bound combining marks
	var text string
	switch v := value.(type) {
	case nil:
		return "NULL", false
	case string:
		if len(v) > maxSourceBytes {
			return fmt.Sprintf("<%d bytes omitted>", len(v)), true
		}
		text = v
	case map[string]any, []any:
		budget := maxSourceBytes
		if !fitsReplayCell(v, &budget, 0) {
			return "<value omitted>", true
		}
		text = fmt.Sprint(v)
	default:
		text = fmt.Sprint(v)
	}
	text = strings.ReplaceAll(core.ReplayText(grant.RedactCredentials(text)), "\n", `\n`)
	if str, ok := value.(string); ok && (str == "" || str == "NULL") {
		text = "'" + text + "'"
	}
	if len(text) <= maxDisplayBytes {
		return text, false
	}
	end := maxDisplayBytes
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + "…", true
}

// ClickHouse arrays, maps and nested tuples may contain a whole result budget
// in a single cell. Stop inspecting as soon as the bounded preview cannot fit.
func fitsReplayCell(value any, budget *int, depth int) bool {
	*budget--
	if *budget < 0 || depth > 8 {
		return false
	}
	switch v := value.(type) {
	case string:
		*budget -= len(v)
	case []any:
		for _, item := range v {
			if !fitsReplayCell(item, budget, depth+1) {
				return false
			}
		}
	case map[string]any:
		for key, item := range v {
			*budget -= len(key)
			if !fitsReplayCell(item, budget, depth+1) {
				return false
			}
		}
	default:
		*budget -= 32 // normalized scalar
	}
	return *budget >= 0
}
