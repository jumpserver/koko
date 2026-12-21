package mongoservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func (r Request) collectionInfo(ctx context.Context, c *mongo.Collection) ([]mongo.CollectionSpecification, error) {
	var specs []mongo.CollectionSpecification
	err := r.command(ctx, "getCollectionInfos", func() (string, error) {
		var err error
		specs, err = c.Database().ListCollectionSpecifications(ctx, bson.D{{Key: "name", Value: c.Name()}})
		return fmt.Sprintf("collections=%d", len(specs)), err
	})
	return specs, err
}

// Partial metadata is useful to a user who can find documents but cannot
// list indexes or read collection options. Unknown fields stay absent.
func (r Request) collectionMetadata(ctx context.Context, c *mongo.Collection, spec *mongo.CollectionSpecification, physical *bson.Binary) (*Result, error) {
	res := &Result{}
	var readOnly bool
	if spec != nil {
		readOnly = spec.ReadOnly || spec.Type == "view"
		res.Validator = json.RawMessage("null")
		if validator, ok := spec.Options.Lookup("validator").DocumentOK(); ok {
			res.ValidationLevel, _ = spec.Options.Lookup("validationLevel").StringValueOK()
			res.ValidationAction, _ = spec.Options.Lookup("validationAction").StringValueOK()
			// A validator can contain arbitrary expressions and literal values.
			var err error
			res.Validator, err = r.boundedJSON(validator, nil)
			if err != nil {
				return nil, err
			}
		}
	}
	var n int64
	err := r.command(ctx, "countDocuments", func() (string, error) {
		var countErr error
		n, countErr = countMatches(ctx, c, queryOptions{filter: bson.D{}}, physical)
		return fmt.Sprintf("matched=%d", n), countErr
	})
	if err == nil {
		res.DocumentCount = &n
	} else if !unauthorized(err) {
		return nil, err
	}
	if !readOnly {
		err = r.command(ctx, "getIndexes", func() (string, error) {
			cur, err := c.Indexes().List(ctx)
			if err != nil {
				return "", err
			}
			defer cur.Close(ctx)
			indexes := []json.RawMessage{}
			totalBytes := 0
			for cur.Next(ctx) {
				d, err := r.boundedJSON(cur.Current, indexSummary)
				if err != nil {
					return "", err
				}
				totalBytes += len(d)
				if totalBytes > maxResponseBytes {
					return "", &ServiceError{"result_too_large", "", "Index metadata exceeds the workspace size budget."}
				}
				indexes = append(indexes, d)
			}
			if err = cur.Err(); err != nil {
				return "", err
			}
			count := int64(len(indexes))
			res.Indexes = indexes
			res.IndexCount = &count
			return fmt.Sprintf("indexes=%d", count), nil
		})
		if err != nil && !unauthorized(err) {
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
		err = r.command(ctx, "connectionStatus", func() (string, error) {
			var statusErr error
			res.AllowedWrites, statusErr = writePrivileges(ctx, c)
			return "connection status returned", statusErr
		})
		// Privilege discovery is best effort, but recording it is mandatory.
		if _, failed := err.(observerError); failed {
			return nil, err
		}
	}
	return res, nil
}

func unauthorized(err error) bool {
	var server mongo.ServerError
	return errors.As(err, &server) && (server.HasErrorCode(13) || server.HasErrorCode(18))
}

func writePrivileges(ctx context.Context, c *mongo.Collection) (*[]string, error) {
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
		return nil, err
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
	return &out, nil
}

// Keep ordered index keys and options, excluding partial filter literals.
func indexSummary(index bson.D) bson.D {
	fields := index[:0]
	for _, field := range index {
		switch field.Key {
		case "name", "key", "v", "unique", "sparse", "hidden", "expireAfterSeconds":
			fields = append(fields, field)
		}
	}
	return fields
}
