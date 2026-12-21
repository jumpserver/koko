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

func (v *Server) checkMongoMask(g *core.Grant, req *mongoservice.Request) error {
	switch req.Operation {
	case "databases", "collections":
		return nil
	case "find", "sample":
		req.RequirePhysical = true
	default:
		return restrictedMongo("")
	}
	// A forced partial or sparse index can disclose membership based on a
	// protected field even when both the filter and projection omit it.
	if len(req.Hint) > 0 {
		return restrictedMongo("hint")
	}
	allowedSortPath := func(path string) bool {
		if !validMongoFieldPath(path) {
			return false
		}
		var prefix string
		for component := range strings.SplitSeq(path, ".") {
			if prefix != "" {
				prefix += "."
			}
			prefix += component
			if _, masked := v.provider.Mask(g, prefix, component, nil); masked {
				return false
			}
		}
		return true
	}
	for _, opt := range []struct {
		field string
		value json.RawMessage
	}{{"filter", req.Filter}, {"projection", req.Projection}, {"sort", req.Sort}} {
		if len(opt.value) == 0 {
			continue
		}
		var doc bson.D
		if err := bson.UnmarshalExtJSON(opt.value, false, &doc); err != nil {
			return restrictedMongo(opt.field)
		}
		if opt.field == "filter" {
			if !safeMongoFilter(doc, 0) {
				return restrictedMongo(opt.field)
			}
			continue
		}
		for _, elem := range doc {
			// Simple projections preserve field names; exposure is checked again
			// on the actual BSON rows. Sorting is observable even without projection.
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
				if !allowedSortPath(elem.Key) {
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

func validMongoFieldPath(path string) bool {
	for component := range strings.SplitSeq(path, ".") {
		if component == "" || component[0] == '$' || component[0] >= '0' && component[0] <= '9' {
			return false
		}
	}
	return true
}

// Like SQL WHERE, supported predicates match the original field values.
// maskMongoDocuments applies the masking policy to the returned documents.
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
			if !validMongoFieldPath(elem.Key) {
				return false
			}
			if scalarMongoFilter(elem.Value) {
				continue
			}
			ops, ok := elem.Value.(bson.D)
			if !ok || len(ops) == 0 {
				return false
			}
			for _, op := range ops {
				switch op.Key {
				case "$eq", "$ne", "$lt", "$lte", "$gt", "$gte":
					if !scalarMongoFilter(op.Value) {
						return false
					}
				case "$in", "$nin":
					values, ok := op.Value.(bson.A)
					if !ok {
						return false
					}
					for _, value := range values {
						if !scalarMongoFilter(value) {
							return false
						}
					}
				default:
					return false
				}
			}
		}
	}
	return true
}

func scalarMongoFilter(value any) bool {
	switch value.(type) {
	case nil, string, bool, int32, int64, float64, bson.ObjectID, bson.DateTime, bson.Decimal128, bson.Binary:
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
