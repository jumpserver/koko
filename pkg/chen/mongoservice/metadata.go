package mongoservice

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Partial metadata is useful to a user who can find documents but cannot
// list indexes or read collection options. Unknown fields stay absent.
func collectionMetadata(ctx context.Context, c *mongo.Collection) (*Result, error) {
	res := &Result{}
	specs, err := c.Database().ListCollectionSpecifications(ctx, bson.D{{Key: "name", Value: c.Name()}})
	if err != nil && !unauthorized(err) {
		return nil, err
	}
	var readOnly bool
	if err == nil {
		if len(specs) == 0 {
			return nil, &ServiceError{"not_found", "", "Collection not found."}
		}
		readOnly = specs[0].ReadOnly || specs[0].Type == "view"
		res.Validator = json.RawMessage("null")
		if validator, ok := specs[0].Options.Lookup("validator").DocumentOK(); ok {
			res.ValidationLevel, _ = specs[0].Options.Lookup("validationLevel").StringValueOK()
			res.ValidationAction, _ = specs[0].Options.Lookup("validationAction").StringValueOK()
			res.Validator, err = boundedJSON(validator)
			if err != nil {
				return nil, err
			}
		}
	}
	n, err := c.CountDocuments(ctx, bson.D{})
	if err == nil {
		res.DocumentCount = &n
	} else if !unauthorized(err) {
		return nil, err
	}
	if !readOnly {
		cur, err := c.Indexes().List(ctx)
		if err == nil {
			defer cur.Close(ctx)
			indexes := []json.RawMessage{}
			totalBytes := 0
			for cur.Next(ctx) {
				d, err := boundedJSON(cur.Current)
				if err != nil {
					return nil, err
				}
				totalBytes += len(d)
				if totalBytes > maxResponseBytes {
					return nil, &ServiceError{"result_too_large", "", "Index metadata exceeds the workspace size budget."}
				}
				indexes = append(indexes, d)
			}
			if err = cur.Err(); err != nil {
				return nil, err
			}
			count := int64(len(indexes))
			res.Indexes = indexes
			res.IndexCount = &count
		} else if !unauthorized(err) {
			return nil, err
		}
	} else {
		zero := int64(0)
		res.IndexCount = &zero
	}
	if res.DocumentCount == nil && res.Validator == nil && res.IndexCount == nil {
		return nil, &ServiceError{"forbidden", "", "MongoDB did not authorize reading collection metadata."}
	}
	if readOnly || strings.HasPrefix(c.Name(), "system.") || c.Database().Name() == "admin" || c.Database().Name() == "config" || c.Database().Name() == "local" {
		none := []string{}
		res.AllowedWrites = &none
	} else {
		res.AllowedWrites = writePrivileges(ctx, c)
	}
	return res, nil
}

func unauthorized(err error) bool {
	var server mongo.ServerError
	return errors.As(err, &server) && (server.HasErrorCode(13) || server.HasErrorCode(18))
}

func writePrivileges(ctx context.Context, c *mongo.Collection) *[]string {
	var status struct {
		AuthInfo struct {
			Privileges *[]struct {
				Resource struct {
					AnyResource bool    `bson:"anyResource"`
					DB          *string `bson:"db"`
					Collection  *string `bson:"collection"`
				} `bson:"resource"`
				Actions []string `bson:"actions"`
			} `bson:"authenticatedUserPrivileges"`
		} `bson:"authInfo"`
	}
	err := c.Database().Client().Database("admin").RunCommand(ctx, bson.D{{Key: "connectionStatus", Value: 1}, {Key: "showPrivileges", Value: true}}).Decode(&status)
	if err != nil || status.AuthInfo.Privileges == nil {
		return nil
	}
	allowed := map[string]bool{}
	for _, p := range *status.AuthInfo.Privileges {
		s := p.Resource
		if !s.AnyResource && (s.DB == nil || s.Collection == nil || (*s.DB != "" && *s.DB != c.Database().Name()) || (*s.Collection != "" && *s.Collection != c.Name())) {
			continue
		}
		for _, a := range p.Actions {
			allowed[a] = true
		}
	}
	out := []string{}
	for _, a := range []string{"insert", "update", "remove"} {
		if allowed[a] || allowed["anyAction"] {
			if a == "remove" {
				a = "delete"
			}
			out = append(out, a)
		}
	}
	return &out
}
