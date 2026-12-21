package engine

import (
	"encoding/json"
	"strings"

	"github.com/jumpserver/koko/pkg/chen/core"
	"github.com/jumpserver/koko/pkg/chen/mongoservice"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func restrictedMongo(field string) error {
	return &mongoservice.ServiceError{Code: "masking_restricted", Field: field, Message: "The data masking policy cannot establish the source of these values."}
}

// MongoDB filters and sorts on the original values. Projections must
// preserve the field names that maskMongoDocuments uses to mask results.
func checkMongoMask(req *mongoservice.Request) error {
	switch req.Operation {
	case "databases", "collections", "insert", "replace", "update", "delete":
		return nil
	case "find", "sample", "metadata", "explain":
		if len(req.Pipeline) != 0 {
			return restrictedMongo("pipeline")
		}
		req.RequirePhysical = true
	default:
		return restrictedMongo("")
	}
	// A forced partial or sparse index can disclose membership based on a
	// protected field even when both the filter and projection omit it.
	if len(req.Hint) > 0 {
		return restrictedMongo("hint")
	}
	for _, opt := range []struct {
		field string
		value json.RawMessage
	}{{"filter", req.Filter}, {"projection", req.Projection}, {"sort", req.Sort}} {
		if len(opt.value) == 0 {
			continue
		}
		var doc bson.D
		var err error
		if opt.field == "sort" {
			doc, err = mongoservice.SortDocument(opt.value)
		} else {
			err = bson.UnmarshalExtJSON(opt.value, false, &doc)
		}
		if err != nil {
			return restrictedMongo(opt.field)
		}
		if opt.field == "filter" {
			if !safeMongoFilter(doc, 0) {
				return restrictedMongo(opt.field)
			}
			continue
		}
		for _, elem := range doc {
			switch opt.field {
			case "projection":
				switch elem.Value {
				case int32(1), int32(0), int64(1), int64(0), true, false:
				default:
					return restrictedMongo(opt.field)
				}
				if strings.Contains(elem.Key, "$") {
					return restrictedMongo(opt.field)
				}
			case "sort":
				if !validMongoFieldPath(elem.Key, false) {
					return restrictedMongo(opt.field)
				}
				switch elem.Value {
				case int32(1), int32(-1), int64(1), int64(-1):
				default:
					return restrictedMongo(opt.field)
				}
			}
		}
	}
	return nil
}

func validMongoFieldPath(path string, allowIndex bool) bool {
	for component := range strings.SplitSeq(path, ".") {
		if component == "" || component[0] == '$' || !allowIndex && component[0] >= '0' && component[0] <= '9' {
			return false
		}
	}
	return true
}

func safeMongoFilter(doc bson.D, depth int) bool {
	if depth > 50 {
		return false
	}
	for _, elem := range doc {
		switch elem.Key {
		case "$and", "$or", "$nor":
			list, ok := elem.Value.(bson.A)
			if !ok || len(list) == 0 {
				return false
			}
			for _, child := range list {
				group, ok := child.(bson.D)
				if !ok || !safeMongoFilter(group, depth+1) {
					return false
				}
			}
		default:
			if !validMongoFieldPath(elem.Key, true) {
				return false
			}
			if !safeMongoCondition(elem.Value, depth) {
				return false
			}
		}
	}
	return true
}

// Keep field predicates separate from expressions and pipelines. MongoDB
// validates the exact operator arguments after the workspace checks their shape.
func safeMongoCondition(value any, depth int) bool {
	if depth > 50 {
		return false
	}
	if scalarMongoFilter(value) {
		return true
	}
	ops, ok := value.(bson.D)
	if !ok || len(ops) == 0 {
		return false
	}
	for _, op := range ops {
		switch op.Key {
		case "$eq", "$ne", "$lt", "$lte", "$gt", "$gte", "$exists", "$regex", "$options", "$size", "$type":
			if !scalarMongoFilter(op.Value) {
				return false
			}
		case "$in", "$nin", "$all", "$mod":
			values, ok := op.Value.(bson.A)
			if !ok {
				return false
			}
			for _, item := range values {
				if !scalarMongoFilter(item) {
					return false
				}
			}
		case "$not":
			if !safeMongoCondition(op.Value, depth+1) {
				return false
			}
		case "$elemMatch":
			doc, ok := op.Value.(bson.D)
			if !ok || !(safeMongoFilter(doc, depth+1) || safeMongoCondition(doc, depth+1)) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func scalarMongoFilter(value any) bool {
	switch value.(type) {
	case nil, string, bool, int32, int64, float64, bson.ObjectID, bson.DateTime, bson.Decimal128, bson.Binary, bson.Regex:
		return true
	}
	return false
}

func (v *Server) maskMongoDocuments(g *core.Grant, documents []json.RawMessage) error {
	var visit func(value any, path string, depth int) (any, error)
	visit = func(value any, path string, depth int) (any, error) {
		if depth > 100 {
			return nil, restrictedMongo("")
		}
		switch x := value.(type) {
		case bson.D:
			for i, e := range x {
				key := e.Key
				if path != "" {
					key = path + "." + e.Key
				}
				if replacement, masked := v.provider.Mask(g, key, e.Key, e.Value); masked {
					x[i].Value = replacement
				} else {
					child, err := visit(e.Value, key, depth+1)
					if err != nil {
						return nil, err
					}
					x[i].Value = child
				}
			}
		case bson.A:
			for i, e := range x {
				child, err := visit(e, path, depth+1)
				if err != nil {
					return nil, err
				}
				x[i] = child
			}
		case bson.CodeWithScope:
			// The scope is a nested document outside a normal field path.
			return nil, restrictedMongo("")
		}
		return value, nil
	}
	for i, raw := range documents {
		var doc bson.D
		if err := bson.UnmarshalExtJSON(raw, true, &doc); err != nil {
			return restrictedMongo("")
		}
		if _, err := visit(doc, "", 0); err != nil {
			return err
		}
		out, err := bson.MarshalExtJSON(doc, true, false)
		if err != nil {
			return restrictedMongo("")
		}
		documents[i] = out
	}
	return nil
}

// A write receipt can include a scalar or a composite _id. Apply the same
// rules as a returned document before the receipt is cached for retries.
func (v *Server) maskMongoWriteID(g *core.Grant, id json.RawMessage) json.RawMessage {
	docs := []json.RawMessage{json.RawMessage(`{"_id":` + string(id) + `}`)}
	// Omit an unreadable ID without reporting a committed write as failed.
	if err := v.maskMongoDocuments(g, docs); err != nil {
		return nil
	}
	var doc struct {
		ID json.RawMessage `json:"_id"`
	}
	if err := json.Unmarshal(docs[0], &doc); err != nil {
		return nil
	}
	return doc.ID
}
