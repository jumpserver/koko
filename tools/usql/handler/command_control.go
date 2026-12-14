package handler

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jumpserver/koko/pkg/commandcontrol"
	"github.com/jumpserver/koko/tools/usql/internal/dbdiagnostic"
	"github.com/jumpserver/koko/tools/usql/metacmd"
	"github.com/xo/usql/stmt"
)

type commandExecutor interface {
	Ready(context.Context, bool) error
	Execute(context.Context, commandcontrol.Request, func(context.Context) error) error
	Closed() bool
}

var (
	errManagedCommand = errors.New("command unavailable in a managed SQL session")
	errCommandTooLong = errors.New("SQL input exceeds the command control limit")
)

func (h *Handler) controlInterrupted(err error) bool {
	if h.control == nil {
		return false
	}
	_, denied := errors.AsType[commandcontrol.DenialNotice](err)
	return denied || h.control.Closed() || errors.Is(err, commandcontrol.ErrSessionCanceled) || errors.Is(err, commandcontrol.ErrCommandCanceled)
}

func (h *Handler) discardPending() {
	h.Reset([]rune{})
	h.bind = nil
	h.input = commandInput{}
}

// Keep the physical input lines for legacy line-oriented rules. A paste may
// put several statements on one line. Each authorization includes that whole
// line and separately carries the exact post-substitution SQL for its driver.
type commandInput struct {
	lines     []string
	size      int
	boundary  bool
	oversized bool
}

func (in *commandInput) readLine(line []rune) error {
	if in.boundary {
		*in = commandInput{}
	}
	if in.oversized {
		return nil
	}
	size := 0
	if len(in.lines) != 0 {
		size++ // newline
	}
	remaining := commandcontrol.MaxCommandBytes - in.size
	if len(line) <= remaining-size {
		for _, r := range line {
			width := utf8.RuneLen(r)
			if width < 0 {
				return errors.New("invalid SQL input")
			}
			size += width
		}
		if size <= remaining {
			in.lines = append(in.lines, string(line))
			in.size += size
			return nil
		}
	}
	*in = commandInput{oversized: true}
	return errCommandTooLong
}

func denyOversized(context.Context) error { return errCommandTooLong }

func (h *Handler) authorize(ctx context.Context, kind commandcontrol.CommandKind, command, raw string, run func(context.Context) error) error {
	req := commandcontrol.Request{Kind: kind, Command: command}
	switch {
	case h.input.oversized || len(command) > commandcontrol.MaxCommandBytes || len(raw) > commandcontrol.MaxCommandBytes:
		req.Command, req.Oversized = "", true
		run = denyOversized
	case command != raw:
		req.Raw = raw
	}
	return h.control.Execute(ctx, req, func(ctx context.Context) error {
		err := run(ctx)
		if err != nil {
			commandcontrol.SetSummary(ctx, auditErrorSummary(err))
		}
		return err
	})
}

// Driver errors can echo arbitrary input or result data. Only diagnostics
// reconstructed entirely from known messages may leave the SQL client.
func auditErrorSummary(err error) string {
	if raw := err.Error(); len(raw) <= 4096 {
		if message := diagnosticMessage(raw); message != dbdiagnostic.Hidden {
			return message
		}
	}
	return "Database command failed; details omitted"
}

// The parser can return an unconsumed portion of its last line without
// calling readLine again.
func (in *commandInput) resumeLine() {
	if in.oversized {
		in.boundary = false
	}
	if in.boundary && len(in.lines) != 0 {
		last := in.lines[len(in.lines)-1]
		in.lines, in.size, in.boundary = []string{last}, len(last), false
	}
}

func (h *Handler) runMeta(name string, args *stmt.Params, runner metacmd.Runner) (opt metacmd.Option, err error) {
	if h.control == nil {
		return runner.Run(h)
	}
	params := string(args.R)
	cmd, raw := `\`+name+params, ""
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if h.u != nil {
		if query := managedMetadataQuery(h.u.Driver, name, params); query != "" {
			args.GetRaw()
			raw := strings.Join(h.input.lines, "\n")
			if raw == "" {
				raw = cmd
			}
			err := h.execute(ctx, h.GetOutput(), opt, "SELECT", query, raw, false)
			return opt, err
		}
	}
	if !allowedMeta(name, params) {
		return opt, h.rejectManagedCommand(ctx, commandcontrol.KindMeta)
	}
	raw = strings.Join(h.input.lines, "\n")
	err = h.authorize(ctx, commandcontrol.KindMeta, cmd, raw, func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		h.metaContext = ctx
		defer func() { h.metaContext = nil }()
		opt, err = runner.Run(h)
		return err
	})
	return opt, err
}

func (h *Handler) rejectManagedCommand(ctx context.Context, kind commandcontrol.CommandKind) error {
	return h.control.Execute(ctx, commandcontrol.LocalRejection(kind), func(context.Context) error { return errManagedCommand })
}

func allowedMeta(name, params string) bool {
	// Parameters of some upstream meta commands perform shell substitutions
	// or expand variables before the handler sees them.
	if strings.ContainsAny(params, "`:") {
		return false
	}
	switch name {
	case "q", "quit", "drivers", "commit", "rollback", "abort":
		return strings.TrimSpace(params) == ""
	case "pset":
		fields := strings.Fields(params)
		if len(fields) == 0 {
			return true
		}
		switch fields[0] {
		case "format", "expanded", "footer", "tuples_only", "null", "fieldsep", "recordsep", "title":
			return true
		}
		return false
	case "?", "begin", "a", "H", "t", "x", "f", "C", "T":
		return true
	case "c", "connect":
		// Keep switches on the current PostgreSQL host and credentials. No
		// URLs, multiple arguments, named connections or local socket paths.
		db := strings.TrimSpace(params)
		return db != "" && strings.IndexFunc(db, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
		}) == -1
	}
	// Other meta commands can generate additional queries or run client-side code.
	return false
}

// A server transaction and its input owner must remain on the same physical
// connection. Unknown endings deliberately retain ownership. A savepoint,
// COMMIT PREPARED, or AND CHAIN does not end the writer's transaction.
var sqlServerNamedCommit = regexp.MustCompile(`^COMMIT TRAN(?:SACTION)? [A-Z_@][A-Z_@0-9$#]*$`)
var mysqlAutocommit = regexp.MustCompile(`(?i)^SET\s+(?:(?:SESSION|LOCAL)\s+|@@(?:(?:SESSION|LOCAL)\s*\.\s*)?)?AUTOCOMMIT\s*:?=\s*(.*)$`)

func (h *Handler) trackTransaction(prefix, sqlstr string) {
	first, _, _ := strings.Cut(prefix, " ")
	driver := h.u.Driver
	switch first {
	case "BEGIN", "START", "SET", "SAVEPOINT", "COMMIT", "END", "ROLLBACK", "ABORT":
	default:
		if driver == "sqlserver" && h.implicitTransactions && h.rawTransactions == 0 {
			// IMPLICIT_TRANSACTIONS OFF leaves any open transaction alive.
			// A later explicit end is the safe ownership boundary.
			h.rawTransactions = 1
		}
		return
	}
	mysql := driver == "mysql" || driver == "oceanbase"
	pg := driver == "postgres"
	oracle := driver == "oracle" || driver == "oboracle" || driver == "dameng"
	words := stmt.FindPrefix(sqlstr, false, mysql, true) + " "
	sql := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(sqlstr), ";"))
	switch first {
	case "BEGIN":
		switch {
		case driver == "sqlserver":
			if strings.HasPrefix(words, "BEGIN TRAN ") || strings.HasPrefix(words, "BEGIN TRANSACTION ") ||
				strings.HasPrefix(words, "BEGIN DISTRIBUTED TRAN ") || strings.HasPrefix(words, "BEGIN DISTRIBUTED TRANSACTION ") {
				if h.implicitTransactions && h.rawTransactions == 0 {
					// SQL Server opens two levels on an explicit BEGIN in this mode.
					h.rawTransactions = 1
				}
				h.rawTransactions++
			}
		case pg, mysql, driver == "clickhouse" && strings.HasPrefix(words, "BEGIN TRANSACTION "):
			h.rawTransactions = 1
		}
	case "START":
		if strings.HasPrefix(words, "START TRANSACTION ") && (pg || mysql || driver == "oboracle" || driver == "dameng") {
			h.rawTransactions = 1
		}
	case "SET":
		switch {
		case oracle && strings.HasPrefix(words, "SET TRANSACTION "):
			h.rawTransactions = 1
		case mysql:
			if m := mysqlAutocommit.FindStringSubmatch(sql); m != nil {
				switch strings.ToUpper(strings.TrimSpace(m[1])) {
				case "1", "ON", "TRUE":
					if h.implicitTransactions {
						h.rawTransactions = 0
					}
					h.implicitTransactions = false
				default:
					h.implicitTransactions = true
				}
			}
		case driver == "sqlserver":
			switch strings.Join(strings.Fields(strings.ToUpper(sql)), " ") {
			case "SET IMPLICIT_TRANSACTIONS ON":
				h.implicitTransactions = true
			case "SET IMPLICIT_TRANSACTIONS OFF":
				h.implicitTransactions = false
			}
		}
	case "SAVEPOINT":
		if oracle || driver == "db2" {
			h.rawTransactions = 1
		}
	default:
		end := strings.Join(strings.Fields(strings.ToUpper(sql)), " ")
		if (pg || mysql) && strings.HasSuffix(end, " AND CHAIN") {
			switch strings.TrimSuffix(end, " AND CHAIN") {
			case "COMMIT", "COMMIT WORK", "ROLLBACK", "ROLLBACK WORK", "END", "ABORT":
				h.rawTransactions = 1
			}
			return
		}
		if h.rawTransactions == 0 {
			return
		}
		end = strings.TrimSuffix(end, " AND NO CHAIN")
		if driver == "sqlserver" && sqlServerNamedCommit.MatchString(end) {
			h.rawTransactions--
			return
		}
		switch end {
		case "COMMIT", "COMMIT WORK", "COMMIT TRAN", "COMMIT TRANSACTION":
			h.rawTransactions--
		case "END", "END WORK", "END TRANSACTION":
			if pg {
				h.rawTransactions--
			}
		case "ROLLBACK", "ROLLBACK WORK", "ROLLBACK TRAN", "ROLLBACK TRANSACTION", "ABORT", "ABORT WORK", "ABORT TRANSACTION":
			h.rawTransactions = 0
		}
	}
}
