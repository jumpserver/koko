package engine

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jumpserver/koko/pkg/chen/core"
	"github.com/mattn/go-runewidth"
)

const (
	replayTableWidth     = 100
	replayColumnWidth    = 48
	replayBlockRows      = 32
	replayBlockColumns   = 8
	replayStatementBytes = 256 << 10
	replayLimitNotice    = "\nStatement replay byte limit reached. Remaining result data omitted."
)

type replayBuffer struct {
	strings.Builder
	limited bool
}

// Append whole lines, keeping room for the notice even when the next row
// cannot fit. The buffer belongs to one statement and grows amortized linearly.
func (b *replayBuffer) add(text string) bool {
	if b.Len()+len(text) > replayStatementBytes-len(replayLimitNotice) {
		b.WriteString(replayLimitNotice)
		b.limited = true
		return false
	}
	b.WriteString(text)
	return true
}

// Format only published, masked cells. Blocks bound the width-sampling work
// and keep wide result sets readable without dropping their later columns.
func recordResultReplay(e *execution, results []*Result, grant *core.Grant) {
	var out replayBuffer
	rows := 0
	for i, result := range results {
		rows += len(result.Rows)
		if !out.limited {
			appendResultReplay(&out, i+1, result, grant)
		}
	}
	e.replayOutput, e.auditRows, e.replayResultSets = out.String(), rows, len(results)
}

func appendResultReplay(out *replayBuffer, set int, result *Result, grant *core.Grant) {
	heading := fmt.Sprintf("Result set %d\nRows: %d  Columns: %d", set, len(result.Rows), len(result.Columns))
	if set > 1 {
		heading = "\n\n" + heading
	}
	if result.Truncated {
		heading += "\nResult limited by the query row or byte limit."
	}
	if !out.add(heading) || len(result.Columns) == 0 {
		return
	}
	for firstRow := 0; firstRow < max(1, len(result.Rows)); firstRow += replayBlockRows {
		lastRow := min(firstRow+replayBlockRows, len(result.Rows))
		for firstCol := 0; firstCol < len(result.Columns); firstCol += replayBlockColumns {
			lastCol := min(firstCol+replayBlockColumns, len(result.Columns))
			if len(result.Columns) > replayBlockColumns || len(result.Rows) > replayBlockRows {
				label := fmt.Sprintf("\nColumns %d–%d", firstCol+1, lastCol)
				if lastRow > firstRow {
					label += fmt.Sprintf("  Rows %d–%d", firstRow+1, lastRow)
				}
				if !out.add(label) {
					return
				}
			}
			if !appendReplayBlock(out, result, grant, firstRow, lastRow, firstCol, lastCol) {
				return
			}
		}
	}
}

func appendReplayBlock(out *replayBuffer, result *Result, grant *core.Grant, firstRow, lastRow, firstCol, lastCol int) bool {
	cols := lastCol - firstCol
	widths := make([]int, cols)
	cells := make([][]string, lastRow-firstRow+1)
	shortened := false
	for r := range cells {
		cells[r] = make([]string, cols)
		for c := range widths {
			col := firstCol + c
			var value any
			if r == 0 {
				value = result.Columns[col].Name
			} else if row := result.Rows[firstRow+r-1]; col < len(row) {
				value = row[col]
			}
			text, abbreviated := replayCell(value, grant)
			cells[r][c] = text
			shortened = shortened || abbreviated
			widths[c] = max(widths[c], min(replayColumnWidth, runewidth.StringWidth(text)))
		}
	}
	// Borders and padding occupy 3*n+1 cells. Leave compact columns at their
	// natural width and share the remaining space among the widest columns.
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
	var border strings.Builder
	border.WriteString("\n+")
	for _, width := range widths {
		border.WriteString(strings.Repeat("-", width+2))
		border.WriteByte('+')
	}
	rule := border.String()
	if !out.add(rule) {
		return false
	}
	for r, row := range cells {
		wrapped := false
		for {
			var line strings.Builder
			line.WriteString("\n|")
			more := false
			for c, text := range row {
				// Truncate at a grapheme boundary, then continue that same cell
				// on the next line; terminal width alone never discards a value.
				fit := runewidth.Truncate(text, widths[c], "")
				line.WriteByte(' ')
				line.WriteString(fit)
				line.WriteString(strings.Repeat(" ", widths[c]-runewidth.StringWidth(fit)))
				line.WriteString(" |")
				row[c] = text[len(fit):]
				more = more || row[c] != ""
			}
			if !out.add(line.String()) {
				return false
			}
			if !more {
				break
			}
			wrapped = true
		}
		if (wrapped || r == 0 || r == len(cells)-1) && !out.add(rule) {
			return false
		}
	}
	return !shortened || out.add("\nSome fields were shortened or omitted.")
}

// Bound work before formatting a potentially large driver value. Redacting the
// complete displayed field before shortening avoids exposing part of a secret.
func replayCell(value any, grant *core.Grant) (string, bool) {
	const maxSourceBytes = 4096
	const maxDisplayBytes = 1024 // display width alone does not bound combining marks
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
	end := maxDisplayBytes - len("…")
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
