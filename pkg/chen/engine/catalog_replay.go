package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/jumpserver/koko/pkg/chen/core"
)

func (req *catalogRequest) describeCatalog(title, unit string, object ...string) {
	var target []string
	for _, name := range append([]string{req.database, req.scope.schema, req.scope.table}, object...) {
		if name != "" {
			target = append(target, name)
		}
	}
	if len(target) != 0 {
		title += " · " + strings.Join(target, " / ")
	}
	req.replay = core.ReplayEvent{Kind: "operation", Title: title, Inline: true}
	req.unit = unit
}

func (v *Server) recordCatalogReplay(ctx context.Context, req *catalogRequest, record core.AuditRecord, outcome string, count int) error {
	event := &req.replay
	if event.Title == "" {
		return v.provider.Record(ctx, req.session.grant, record)
	}
	if outcome == "requested" {
		record.Replay = &core.ReplayEvent{Suppress: true}
		if err := v.provider.Record(ctx, req.session.grant, record); err != nil {
			return err
		}
		record.Replay = event
		return core.StartReplay(v.provider, req.session.grant, &record)
	}
	if outcome == "succeeded" && req.unit != "" && event.Failure == "" {
		event.Detail = fmt.Sprintf("%s: %d", req.unit, count)
	}
	record.Replay = event
	return v.provider.Record(ctx, req.session.grant, record)
}
