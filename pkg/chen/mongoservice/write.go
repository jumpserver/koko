package mongoservice

import (
	"context"
	"encoding/json"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func idJSON(value any) (json.RawMessage, error) {
	data, err := bson.MarshalExtJSON(bson.D{{Key: "id", Value: value}}, true, false)
	if err != nil {
		return nil, err
	}
	var wrapped struct {
		ID json.RawMessage `json:"id"`
	}
	err = json.Unmarshal(data, &wrapped)
	return wrapped.ID, err
}

func singleSelector(r Request) (bson.D, any, error) {
	id, err := operand(r.ID, "id")
	if err != nil {
		return nil, nil, err
	}
	if _, array := id.(bson.A); array {
		return nil, nil, invalid("id", "A document identifier cannot be an array.")
	}
	// An object identifier is a literal value, even if one of its keys starts with '$'.
	filter := bson.D{{Key: "_id", Value: bson.D{{Key: "$eq", Value: id}}}}
	return filter, id, nil
}

func fieldPatch(raw json.RawMessage) (bson.D, error) {
	d, err := document(raw, "update", false)
	if err != nil {
		return nil, err
	}
	if len(d) == 0 {
		return nil, invalid("update", "No field edits were supplied.")
	}
	for _, op := range d {
		if op.Key != "$set" && op.Key != "$unset" {
			return nil, invalid("update", "Only $set and $unset field edits are supported.")
		}
		fields, ok := op.Value.(bson.D)
		if !ok || len(fields) == 0 {
			return nil, invalid("update", "A field edit must contain at least one path.")
		}
		for _, field := range fields {
			parts := strings.Split(field.Key, ".")
			if parts[0] == "_id" {
				return nil, invalid("id", "MongoDB document _id is immutable.")
			}
			for _, part := range parts {
				if part == "" || strings.HasPrefix(part, "$") {
					return nil, invalid("update", "Field paths must contain explicit names or numeric array positions.")
				}
			}
		}
	}
	return d, nil
}

func writeOne(ctx context.Context, coll *mongo.Collection, r Request) (*Result, error) {
	if r.Operation == "insert" {
		doc, err := document(r.Document, "document", false)
		if err != nil {
			return nil, err
		}
		out, err := coll.InsertOne(ctx, doc)
		if err != nil {
			return nil, err
		}
		id, err := idJSON(out.InsertedID)
		if err != nil {
			return nil, err
		}
		one := int64(1)
		return &Result{Affected: &one, ID: id}, nil
	}
	filter, id, err := singleSelector(r)
	if err != nil {
		return nil, err
	}
	var affected int64
	switch r.Operation {
	case "replace":
		doc, err := document(r.Document, "document", false)
		if err != nil {
			return nil, err
		}
		out, err := coll.ReplaceOne(ctx, filter, doc)
		if err != nil {
			return nil, err
		}
		affected = out.MatchedCount
	case "update":
		patch, err := fieldPatch(r.Update)
		if err != nil {
			return nil, err
		}
		out, err := coll.UpdateOne(ctx, filter, patch)
		if err != nil {
			return nil, err
		}
		affected = out.MatchedCount
	case "delete":
		out, err := coll.DeleteOne(ctx, filter)
		if err != nil {
			return nil, err
		}
		affected = out.DeletedCount
	default:
		return nil, invalid("operation", "Unsupported write.")
	}
	if affected == 0 {
		return nil, &ServiceError{"not_found", "", "The document no longer exists."}
	}
	ejson, err := idJSON(id)
	if err != nil {
		return nil, err
	}
	return &Result{ID: ejson, Affected: &affected}, nil
}
