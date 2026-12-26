package engine

import (
	"context"

	goora "github.com/sijms/go-ora/v2"
)

// The worker has already authorized and rechecked this generated table
// SELECT. Keep the same physical SQL, row cap, cancellation and audit path.
// Never reuse a width estimate from a prior page or an approval wait.
func (e *execution) oraclePreviewContext(ctx context.Context, c *console, physical string, masking bool) context.Context {
	p := e.browse.plan
	if p == nil || !p.oraclePreview || !p.view.Supported || p.view.PageSize != 50 ||
		p.action != "page" || p.fetchSize != 0 || p.sourceResultID != "" || p.sql != physical ||
		p.table.View || masking || len(e.policyWarnings) != 0 ||
		c.manual || c.manualTx != nil || e.submitReview || e.confirmWarnings {
		return ctx
	}
	e.mu.RLock()
	reviewed := e.view.Review != nil || len(e.confirmationDecisions) > 0
	e.mu.RUnlock()
	if reviewed {
		return ctx
	}
	// One lookahead row; the driver reserves its own EOF position.
	return goora.WithChenPrefetch(ctx, p.view.PageSize+1)
}
