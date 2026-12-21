package mongoservice

import (
	"encoding/json"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func operand(raw json.RawMessage, field string) (any, error) {
	maxSize := 256 << 10
	if field == "document" || field == "update" {
		maxSize = 16 << 20
	}
	if len(raw) == 0 || len(raw) > maxSize || !json.Valid(raw) {
		return nil, invalid(field, "Expected a valid, size-bounded Extended JSON value.")
	}
	// The BSON decoder decodes a document at the top level. A wrapper preserves
	// scalar identifiers, ordered sort documents, array pipelines and BSON tags.
	wrapped := make([]byte, 0, len(raw)+8)
	wrapped = append(wrapped, `{"v":`...)
	wrapped = append(wrapped, raw...)
	wrapped = append(wrapped, '}')
	var d bson.D
	if err := bson.UnmarshalExtJSON(wrapped, false, &d); err != nil || len(d) != 1 {
		return nil, invalid(field, "Invalid Extended JSON or BSON value.")
	}
	if err := checkValue(d[0].Value, field, 0); err != nil {
		return nil, err
	}
	return d[0].Value, nil
}

func checkValue(value any, field string, depth int) error {
	if depth > 100 {
		return invalid(field, "The BSON nesting depth exceeds 100.")
	}
	switch v := value.(type) {
	case bson.D:
		seen := make(map[string]struct{}, len(v))
		for _, entry := range v {
			if _, exists := seen[entry.Key]; exists || strings.ContainsRune(entry.Key, 0) {
				return invalid(field, "BSON field names must be unique and cannot contain NUL.")
			}
			seen[entry.Key] = struct{}{}
			switch entry.Key {
			case "$where", "$function", "$accumulator":
				return invalid(field, "Server-side JavaScript is unavailable in the document workspace.")
			}
			if err := checkValue(entry.Value, field, depth+1); err != nil {
				return err
			}
		}
	case bson.A:
		for _, entry := range v {
			if err := checkValue(entry, field, depth+1); err != nil {
				return err
			}
		}
	case bson.JavaScript, bson.CodeWithScope:
		return invalid(field, "Executable BSON is unavailable in the document workspace.")
	}
	return nil
}

func document(raw json.RawMessage, field string, optional bool) (bson.D, error) {
	if len(raw) == 0 && optional {
		return bson.D{}, nil
	}
	v, err := operand(raw, field)
	if err != nil {
		return nil, err
	}
	d, ok := v.(bson.D)
	if !ok {
		return nil, invalid(field, "Expected a BSON document.")
	}
	return d, nil
}

// SortDocument preserves sort key order for both documents and field pairs.
// Masking checks and execution must interpret both formats identically.
func SortDocument(raw json.RawMessage) (bson.D, error) {
	if len(raw) == 0 {
		return bson.D{}, nil
	}
	v, err := operand(raw, "sort")
	if err != nil {
		return nil, err
	}
	switch s := v.(type) {
	case bson.D:
		return s, nil
	case bson.A:
		d := bson.D{}
		for _, item := range s {
			p, ok := item.(bson.A)
			if !ok || len(p) != 2 {
				return nil, invalid("sort", "Expected [field, direction] pairs.")
			}
			name, ok := p[0].(string)
			if !ok || name == "" {
				return nil, invalid("sort", "A sort field must be a nonempty string.")
			}
			d = append(d, bson.E{Key: name, Value: p[1]})
		}
		if err = checkValue(d, "sort", 0); err != nil {
			return nil, err
		}
		return d, nil
	default:
		return nil, invalid("sort", "Sort must be a document or an ordered array of field pairs.")
	}
}

func decodeCollation(raw json.RawMessage) (bson.D, *options.Collation, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	d, err := document(raw, "collation", false)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range d {
		switch e.Key {
		case "locale", "caseFirst", "alternate", "maxVariable":
			if _, ok := e.Value.(string); !ok {
				return nil, nil, invalid("collation", "Expected a string collation option.")
			}
		case "caseLevel", "numericOrdering", "normalization", "backwards":
			if _, ok := e.Value.(bool); !ok {
				return nil, nil, invalid("collation", "Expected a boolean collation option.")
			}
		case "strength":
			switch n := e.Value.(type) {
			case int32:
				if n < 1 || n > 5 {
					return nil, nil, invalid("collation", "Strength must be between 1 and 5.")
				}
			case int64:
				if n < 1 || n > 5 {
					return nil, nil, invalid("collation", "Strength must be between 1 and 5.")
				}
			default:
				return nil, nil, invalid("collation", "Expected integer strength.")
			}
		default:
			return nil, nil, invalid("collation", "Unknown collation setting.")
		}
	}
	encoded, err := bson.Marshal(d)
	if err != nil {
		return nil, nil, invalid("collation", "Invalid BSON collation.")
	}
	var opt options.Collation
	if err = bson.Unmarshal(encoded, &opt); err != nil || opt.Locale == "" {
		return nil, nil, invalid("collation", "Collation requires a locale.")
	}
	return d, &opt, nil
}

type queryOptions struct {
	filter, projection, sort, collation bson.D
	collationOption                     *options.Collation
	hint                                any
}

func parseQueryOptions(r Request) (q queryOptions, err error) {
	if q.filter, err = document(r.Filter, "filter", true); err != nil {
		return
	}
	if q.projection, err = document(r.Projection, "projection", true); err != nil {
		return
	}
	if q.sort, err = SortDocument(r.Sort); err != nil {
		return
	}
	if q.collation, q.collationOption, err = decodeCollation(r.Collation); err != nil {
		return
	}
	if len(r.Hint) > 0 {
		q.hint, err = operand(r.Hint, "hint")
		if err != nil {
			return
		}
		switch h := q.hint.(type) {
		case string:
			if h == "" {
				err = invalid("hint", "Expected an index name.")
			}
		case bson.D:
			if len(h) == 0 {
				err = invalid("hint", "Expected index keys.")
			}
		default:
			err = invalid("hint", "Expected an index name or key document.")
		}
	}
	return
}

func readOnlyPipeline(raw json.RawMessage) ([]bson.D, error) {
	v, err := operand(raw, "pipeline")
	if err != nil {
		return nil, err
	}
	a, ok := v.(bson.A)
	if !ok || len(a) > 100 {
		return nil, invalid("pipeline", "Expected an array of at most 100 stages.")
	}
	pipeline := make([]bson.D, 0, len(a))
	for _, item := range a {
		d, ok := item.(bson.D)
		if !ok || len(d) != 1 {
			return nil, invalid("pipeline", "Each pipeline stage must contain exactly one stage operator.")
		}
		// Only stages that read the input collection and do not contain nested
		// pipelines belong here. Never pass arbitrary stage names to MongoDB.
		switch d[0].Key {
		case "$match", "$project", "$set", "$addFields", "$unset", "$sort", "$skip", "$limit", "$group", "$count", "$unwind", "$replaceRoot", "$replaceWith", "$sortByCount", "$bucket", "$bucketAuto", "$sample", "$setWindowFields", "$fill", "$redact":
		default:
			return nil, invalid("pipeline", "This pipeline stage is unavailable in the single-collection read-only workspace.")
		}
		pipeline = append(pipeline, d)
	}
	return pipeline, nil
}
