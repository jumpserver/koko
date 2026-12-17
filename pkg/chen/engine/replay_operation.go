package engine

import (
	"fmt"
	"strings"

	"github.com/jumpserver/koko/pkg/chen/core"
)

func (e *execution) replayOperation(database, sql string) *core.ReplayEvent {
	event := &core.ReplayEvent{Kind: "operation", Important: true}
	switch {
	case e.transactionAction != "":
		event.Kind = "transaction"
		switch e.transactionAction {
		case "manual":
			event.Title = "Enable manual transactions"
		case "auto":
			event.Title = "Enable autocommit"
		case "commit":
			event.Title = "Commit transaction"
		case "rollback":
			event.Title = "Roll back transaction"
		}
	case e.browse != nil && e.browse.plan != nil:
		p := e.browse.plan
		target := strings.TrimPrefix(p.view.Schema+"."+p.view.Table, ".")
		event.Title = fmt.Sprintf("Browse %s · %s (offset %d, page size %d)", target, p.action, p.view.Offset, p.view.PageSize)
		if e.export != nil {
			event.Title = "Export " + target + " to " + strings.ToUpper(e.export.format)
		}
		if p.replayPredicate != "" {
			event.Title += " · WHERE " + p.replayPredicate
		} else if p.view.Where != "" {
			event.Title += " · custom WHERE (expression omitted)"
		}
		if p.orderSQL != "" && p.action != "count" {
			event.Title += " · ORDER BY " + p.orderSQL
		}
	case e.export != nil:
		event.Kind = "sql"
		event.Title = "Export " + strings.ToUpper(e.export.format) + "\n" + sql
	case e.queryPage != nil:
		p := e.queryPage
		event.Kind = "sql"
		event.Title = fmt.Sprintf("Query results · %s (offset %d, page size %d)\n%s", p.action, p.view.Offset, p.view.PageSize, sql)
	default:
		event.Kind = "sql"
		if database == "" {
			database = "sql"
		}
		event.Title = database + " > " + sql
	}
	return event
}

func replayRows(n int64) string {
	if n == 1 {
		return "1 row"
	}
	return fmt.Sprintf("%d rows", n)
}

// Use the same masked diagnostic as the console. The execution state can
// confirm a user cancellation even when the database diagnostic is hidden.
func replayFailure(view ExecutionView) string {
	code, message := view.Error.Code, view.Error.Message
	switch {
	case code == "command_rejected_by_acl":
		message = "Rejected by command filter"
	case message == code:
		message = strings.ReplaceAll(code, "_", " ")
	}
	if view.Status == "canceled" && view.CancelReason == "user" {
		if message == hiddenDatabaseDiagnostic {
			message = "Canceled by user"
		} else {
			message = "Canceled by user · " + message
		}
	}
	return code + " · " + message
}

func replayTransaction(tx *TransactionOutcome) string {
	switch tx.Outcome {
	case "committed":
		return "Transaction committed"
	case "rolled_back":
		return "Transaction rolled back"
	case "implicit_commit":
		return "Implicit commit"
	case "unknown":
		return "Transaction outcome unknown"
	}
	if tx.State == "active" {
		return "Transaction active"
	}
	if tx.Action == "manual" {
		return "Manual mode enabled"
	}
	if tx.Action == "auto" {
		return "Autocommit enabled"
	}
	return ""
}

func (req *catalogRequest) describeCatalogOperation() {
	scope := req.scope
	title, unit := "Browse catalog", "items"
	switch scope.operation {
	case "databases":
		title, unit = "List databases", "databases"
	case "schemas":
		title, unit = "List schemas", "schemas"
	case "objects":
		title, unit = "List objects", "objects"
		if scope.kind != "" {
			title += " (" + scope.kind + ")"
		}
	case "overview":
		title = "Browse " + scope.section
	case "columns", "inspect":
		title, unit = "View columns", "columns"
		if scope.operation == "inspect" {
			title = "Inspect table structure"
		}
	case "ddl":
		title, unit = "View DDL definition", ""
	case "diagram":
		title, unit = "View relationship diagram", scope.section
	case "ai":
		title, unit = "Read schema for AI tool", "objects"
	}
	req.describeCatalog(title, unit)
}
