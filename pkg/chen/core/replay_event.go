package core

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/jumpserver/koko/sdk-go/model"
)

// ReplayText preserves printable terminal text and line breaks. Render control
// bytes and direction overrides literally, including ones supplied in SQL.
func ReplayText(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	var text strings.Builder
	for _, ch := range value {
		switch {
		case ch == '\n':
			text.WriteRune(ch)
		case unicode.IsControl(ch) || unicode.Is(unicode.Bidi_Control, ch) || ch == '\u2028' || ch == '\u2029':
			quoted := strconv.QuoteRuneToASCII(ch)
			text.WriteString(quoted[1 : len(quoted)-1])
		default:
			text.WriteRune(ch)
		}
	}
	return text.String()
}

func replayExcerpt(text string, limit int, suffix string) string {
	if len(text) <= limit {
		return text
	}
	for !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit] + suffix
}

func (g *Grant) replayText(s string) string {
	return ReplayText(g.RedactCredentials(s))
}

func replayLine(at time.Time, ref uint64, color, title string) string {
	label := ""
	if ref != 0 {
		label = fmt.Sprintf(" #%d", ref)
	}
	prefix := at.UTC().Format("15:04:05") + label
	title = strings.ReplaceAll(title, "\n", "\n"+strings.Repeat(" ", len(prefix)+2))
	return "\x1b[38;5;248m" + prefix + "\x1b[0m  \x1b[" + color + "m" + title + "\x1b[0m"
}

func replayTitleColor(kind string) string {
	switch kind {
	case "sql":
		return "1;38;5;80"
	case "transaction":
		return "1;38;5;176"
	case "warning":
		return "1;33"
	default:
		return "39"
	}
}

const replayWidth = 110

func replayHeading(g *Grant, e *ReplayEvent) string {
	title := g.replayText(e.Title)
	if e.Kind != "sql" && e.Kind != "transaction" {
		title = strings.ReplaceAll(title, "\n", `\n`)
	}
	return replayExcerpt(title, 4096, "… [shortened in replay]")
}

// A catalog request can update its own single-line heading in place. Keep
// interleaved operations intact and identify their completion by sequence.
func replayFrame(g *Grant, r AuditRecord, at time.Time, ref uint64, begin bool) (text, marker string, inline uint64) {
	e := r.Replay
	title := replayHeading(g, e)
	heading := replayLine(at, ref, replayTitleColor(e.Kind), title)
	if begin {
		if e.Important {
			marker = title
			heading = "\n" + heading
		}
		if r.ReplayOutput != "" {
			heading += "\n\x1b[" + replayTitleColor("sql") + "m" + g.replayText(r.ReplayOutput) + "\x1b[0m"
		} else if e.Inline && !strings.Contains(title, "\n") && ansi.StringWidth(heading) < replayWidth {
			inline = ref
		}
		return heading, marker, inline
	}
	detail, failure := e.Detail, e.Failure
	if failure == "" {
		failure = r.Error
	}
	color := "38;5;108"
	switch {
	case failure != "":
		detail = "ERROR: " + failure
		color, marker = "1;31", "ERROR · "+title
	case r.RiskLevel == model.WarningLevel || e.Kind == "warning":
		detail = strings.TrimSpace("Policy warning  " + detail)
		color, marker = "33", "Warning · "+title
	case ref == 0 && e.Important:
		marker = title
	}
	if ref != 0 {
		if detail == "" {
			detail = "Completed"
		}
		detail += fmt.Sprintf(" (%d ms)", max(0, r.FinishedAt.Sub(e.started).Milliseconds()))
	}
	detail = replayExcerpt(g.replayText(detail), 4096, "… [shortened in replay]")
	switch {
	case e.Inline && ref != 0 && g.replayInline == ref:
		text = "\x1b[1A\r\x1b[2K" + heading
	case ref == 0:
		text = heading
	default:
		text = replayLine(at, ref, color, detail)
		detail = ""
	}
	if detail != "" {
		text += "  \x1b[" + color + "m" + detail + "\x1b[0m"
	}
	if failure == "" && r.ReplayOutput != "" {
		text += "\n" + g.replayText(r.ReplayOutput)
	}
	return text, marker, 0
}

func (p *CoreProvider) StartReplay(g *Grant, record *AuditRecord) error {
	if record.Replay == nil || record.Replay.Suppress {
		return nil
	}
	return p.replays.event(g, *record, true)
}

func (p *CoreProvider) FinishReplay(g *Grant, record AuditRecord) error {
	if record.Replay == nil {
		record.Replay = &ReplayEvent{Kind: "sql", Title: record.SQL, Important: true, Detail: record.Output, Failure: record.Error}
	}
	if record.Replay.Suppress && record.Replay.Failure == "" && record.Error == "" {
		return nil
	}
	return p.replays.event(g, record, false)
}
