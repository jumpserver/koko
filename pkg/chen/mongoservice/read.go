package mongoservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// collectPage also accounts for oversized documents. On a byte-budget boundary
// the next request starts at the first unread document, not offset + pageSize.
func collectPage(ctx context.Context, cur *mongo.Cursor, offset int64, size int) (*Result, error) {
	defer cur.Close(ctx)
	res := &Result{Documents: []json.RawMessage{}}
	bytes, consumed := 0, 0
	for cur.Next(ctx) {
		if consumed >= size {
			res.HasMore = true
			break
		}
		if len(cur.Current) > maxResponseBytes {
			res.SkippedOversize++
			consumed++
			continue
		}
		data, err := bson.MarshalExtJSON(cur.Current, true, false)
		if err != nil {
			return nil, err
		}
		if len(data) > maxResponseBytes {
			res.SkippedOversize++
			consumed++
			continue
		}
		if bytes+len(data) > maxResponseBytes {
			res.HasMore = true
			break
		}
		bytes += len(data)
		consumed++
		res.Documents = append(res.Documents, data)
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	if res.HasMore {
		next := offset + int64(consumed)
		res.NextOffset = &next
	}
	return res, nil
}

func readOperation(ctx context.Context, coll *mongo.Collection, r Request, physical *bson.Binary) (*Result, error) {
	size := r.PageSize
	if size == 0 {
		size = 25
	}
	if r.Operation == "sample" {
		if r.PageSize == 0 {
			size = 20
		}
		res, err := r.find(ctx, coll, queryOptions{filter: bson.D{}}, 0, int64(size), size, physical)
		if err == nil {
			res.Sampled = len(res.Documents)
			res.NextOffset = nil
			res.HasMore = false
		}
		return res, err
	}
	q, err := parseQueryOptions(r)
	if err != nil {
		return nil, err
	}
	if r.Operation == "aggregate" || r.Operation == "preview" || (r.Operation == "explain" && len(r.Pipeline) > 0) {
		pipeline, err := readOnlyPipeline(r.Pipeline)
		if err != nil {
			return nil, err
		}
		if r.Operation == "explain" {
			return explainQuery(ctx, coll, r, q, pipeline, nil)
		}
		if r.Operation == "preview" {
			// The stage preview runs on a bounded input sample. Full execution uses the whole collection.
			pipeline = append([]bson.D{{{Key: "$limit", Value: int64(20)}}}, pipeline...)
			if r.PageSize == 0 {
				size = 5
			}
			if size > 20 {
				return nil, invalid("pageSize", "Stage preview is limited to 20 documents.")
			}
		}
		if r.Offset > 0 {
			pipeline = append(pipeline, bson.D{{Key: "$skip", Value: r.Offset}})
		}
		pipeline = append(pipeline, bson.D{{Key: "$limit", Value: int64(size + 1)}})
		opts := options.Aggregate().SetAllowDiskUse(r.AllowDiskUse).SetBatchSize(int32(size + 1))
		if q.hint != nil {
			opts.SetHint(q.hint)
		}
		if q.collationOption != nil {
			opts.SetCollation(q.collationOption)
		}
		cur, err := coll.Aggregate(ctx, pipeline, opts)
		if err != nil {
			return nil, err
		}
		return collectPage(ctx, cur, r.Offset, size)
	}
	if r.Operation == "explain" {
		return explainQuery(ctx, coll, r, q, nil, physical)
	}

	// Give the default and custom sort orders a stable tie-breaker between pages.
	q.sort = stableSort(q.sort)
	remaining := int64(size + 1)
	if r.Limit > 0 {
		if r.Offset >= r.Limit {
			remaining = 0
		} else {
			remaining = min(remaining, r.Limit-r.Offset)
		}
	}
	res, err := r.find(ctx, coll, q, r.Skip+r.Offset, remaining, size, physical)
	if err != nil {
		return nil, err
	}
	var matched int64
	err = r.command(ctx, "countDocuments", func() (string, error) {
		var countErr error
		matched, countErr = countMatches(ctx, coll, q, physical)
		return fmt.Sprintf("matched=%d", matched), countErr
	})
	if err != nil {
		// CountDocuments uses aggregation. A valid find (e.g. $near) may not
		// have a valid equivalent count; leave its total unknown.
		var server mongo.ServerError
		if errors.As(err, &server) && !mongo.IsTimeout(err) && (physical == nil || unauthorized(err)) {
			return res, nil
		}
		return nil, err
	}
	total := max(int64(0), matched-r.Skip)
	if r.Limit > 0 {
		total = min(total, r.Limit)
	}
	res.Total = &total
	res.MatchedTotal = &matched
	return res, nil
}

func (r Request) find(ctx context.Context, coll *mongo.Collection, q queryOptions, skip, remaining int64, size int, physical *bson.Binary) (*Result, error) {
	var res *Result
	err := r.command(ctx, "find", func() (string, error) {
		batch := size + 1
		if r.Operation == "sample" {
			batch = size
		}
		cur, err := findPage(ctx, coll, q, skip, max(1, remaining), int32(batch), physical)
		if err != nil {
			return "", err
		}
		res, err = collectPage(ctx, cur, r.Offset, size)
		if err != nil {
			return "", err
		}
		if remaining == 0 {
			res = &Result{Documents: []json.RawMessage{}}
		}
		return fmt.Sprintf("returned=%d", len(res.Documents)), nil
	})
	return res, err
}

// A masked read must bind the server command to the physical collection UUID.
// Reading the catalog before and after a name-based find cannot enforce that binding.
func findPage(ctx context.Context, coll *mongo.Collection, q queryOptions, skip, limit int64, batch int32, physical *bson.Binary) (*mongo.Cursor, error) {
	if physical != nil {
		cmd := append(q.findCommand(coll.Name(), skip, limit), bson.E{Key: "collectionUUID", Value: *physical}, bson.E{Key: "batchSize", Value: batch})
		return coll.Database().RunCommandCursor(ctx, cmd)
	}
	opts := options.Find().SetLimit(limit).SetBatchSize(batch).SetSkip(skip)
	if len(q.sort) > 0 {
		opts.SetSort(q.sort)
	}
	if len(q.projection) > 0 {
		opts.SetProjection(q.projection)
	}
	if q.hint != nil {
		opts.SetHint(q.hint)
	}
	if q.collationOption != nil {
		opts.SetCollation(q.collationOption)
	}
	return coll.Find(ctx, q.filter, opts)
}

func countMatches(ctx context.Context, coll *mongo.Collection, q queryOptions, physical *bson.Binary) (int64, error) {
	if physical == nil {
		opts := options.Count()
		if q.hint != nil {
			opts.SetHint(q.hint)
		}
		if q.collationOption != nil {
			opts.SetCollation(q.collationOption)
		}
		return coll.CountDocuments(ctx, q.filter, opts)
	}
	pipeline := mongo.Pipeline{{{Key: "$match", Value: q.filter}}, {{Key: "$count", Value: "n"}}}
	cmd := bson.D{{Key: "aggregate", Value: coll.Name()}, {Key: "collectionUUID", Value: *physical}, {Key: "pipeline", Value: pipeline}, {Key: "cursor", Value: bson.D{}}}
	cur, err := coll.Database().RunCommandCursor(ctx, q.commandOptions(cmd))
	if err != nil {
		return 0, err
	}
	defer cur.Close(ctx)
	if !cur.Next(ctx) {
		return 0, cur.Err()
	}
	var row struct {
		N int64 `bson:"n"`
	}
	err = cur.Decode(&row)
	return row.N, err
}

func stableSort(fields bson.D) bson.D {
	for _, field := range fields {
		if field.Key == "_id" || field.Key == "$natural" {
			return fields
		}
	}
	return append(fields, bson.E{Key: "_id", Value: 1})
}

func (q queryOptions) commandOptions(cmd bson.D) bson.D {
	if q.hint != nil {
		cmd = append(cmd, bson.E{Key: "hint", Value: q.hint})
	}
	if q.collationOption != nil {
		cmd = append(cmd, bson.E{Key: "collation", Value: q.collation})
	}
	return cmd
}

func (q queryOptions) findCommand(name string, skip, limit int64) bson.D {
	cmd := bson.D{{Key: "find", Value: name}, {Key: "filter", Value: q.filter}}
	if len(q.sort) > 0 {
		cmd = append(cmd, bson.E{Key: "sort", Value: q.sort})
	}
	if len(q.projection) > 0 {
		cmd = append(cmd, bson.E{Key: "projection", Value: q.projection})
	}
	if skip > 0 {
		cmd = append(cmd, bson.E{Key: "skip", Value: skip})
	}
	if limit > 0 {
		cmd = append(cmd, bson.E{Key: "limit", Value: limit})
	}
	return q.commandOptions(cmd)
}

func explainQuery(ctx context.Context, coll *mongo.Collection, r Request, q queryOptions, pipeline []bson.D, physical *bson.Binary) (*Result, error) {
	var cmd bson.D
	if pipeline != nil {
		cmd = bson.D{{Key: "aggregate", Value: coll.Name()}, {Key: "pipeline", Value: pipeline}, {Key: "cursor", Value: bson.D{}}, {Key: "allowDiskUse", Value: r.AllowDiskUse}}
		cmd = q.commandOptions(cmd)
	} else {
		q.sort = stableSort(q.sort)
		cmd = q.findCommand(coll.Name(), r.Skip, r.Limit)
	}
	if physical != nil {
		cmd = append(cmd, bson.E{Key: "collectionUUID", Value: *physical})
	}
	result := &Result{}
	err := r.command(ctx, "explain", func() (string, error) {
		raw, err := coll.Database().RunCommand(ctx, bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: "executionStats"}}).Raw()
		if err != nil {
			return "", err
		}
		result.Plan, err = r.boundedJSON(raw, planSummary)
		return "plan returned", err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Plans can repeat operands in filters, index bounds and engine-specific
// text. Keep only the stage structure, index information and counters.
func planSummary(doc bson.D) bson.D {
	out := doc[:0]
	for _, field := range doc {
		switch field.Key {
		case "queryPlanner", "winningPlan", "queryPlan", "rejectedPlans", "executionStats", "executionStages",
			"inputStage", "inputStages", "outerStage", "innerStage", "thenStage", "elseStage", "shards":
			switch child := field.Value.(type) {
			case bson.D:
				field.Value = planSummary(child)
			case bson.A:
				children := child[:0]
				for _, item := range child {
					if node, ok := item.(bson.D); ok {
						children = append(children, planSummary(node))
					}
				}
				field.Value = children
			default:
				continue
			}
		case "explainVersion", "namespace", "stage", "planNodeId", "indexName", "keyPattern", "direction",
			"isMultiKey", "isUnique", "isSparse", "isPartial", "executionSuccess", "nReturned", "executionTimeMillis",
			"executionTimeMillisEstimate", "totalKeysExamined", "totalDocsExamined", "keysExamined", "docsExamined",
			"works", "advanced", "seeks", "usedDisk", "spills", "ok":
		default:
			continue
		}
		out = append(out, field)
	}
	return out
}

// UUID-bound reads serve masked sessions. Only emit a structural summary
// for those requests, omitting content without a safe summary.
func (r Request) boundedJSON(raw bson.Raw, summary func(bson.D) bson.D) (json.RawMessage, error) {
	if len(raw) > maxResponseBytes {
		return nil, &ServiceError{"result_too_large", "", "Response exceeds the workspace size budget."}
	}
	var doc any = raw
	if r.RequirePhysical {
		if summary == nil {
			return nil, nil
		}
		var fields bson.D
		if err := bson.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		doc = summary(fields)
	}
	data, err := bson.MarshalExtJSON(doc, true, false)
	if len(data) > maxResponseBytes {
		return nil, &ServiceError{"result_too_large", "", "Response exceeds the workspace size budget."}
	}
	return data, err
}
