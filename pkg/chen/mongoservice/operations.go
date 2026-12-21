package mongoservice

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// CommandObserver tracks the individual database calls in compound reads.
// A recorder failure must never be mistaken for an optional database diagnostic.
type CommandObserver interface {
	BeginCommand(context.Context, string) error
	EndCommand(name, output string, failure error) error
}

type observerError struct{ error }

func (r Request) command(ctx context.Context, name string, run func() (string, error)) error {
	if r.Observer == nil {
		_, err := run()
		return err
	}
	if err := r.Observer.BeginCommand(ctx, name); err != nil {
		return observerError{err}
	}
	output, err := run()
	var failure error
	if err != nil {
		failure = serviceError(err, r.RedactDiagnostic)
	}
	if auditErr := r.Observer.EndCommand(name, output, failure); auditErr != nil {
		return observerError{auditErr}
	}
	// Keep the original driver error for the caller's partial-result policy.
	return err
}

// Request contains typed workbench operations. BSON operands are Extended JSON so that
// object key order, ObjectID, Decimal128, dates and 64-bit integers survive transport.
type Request struct {
	Observer         CommandObserver     `json:"-"`
	AllowDiskUse     bool                `json:"allowDiskUse,omitempty"`
	RequirePhysical  bool                `json:"-"`
	RedactDiagnostic func(string) string `json:"-"`
	Operation        string              `json:"operation"`
	Database         string              `json:"database,omitempty"`
	Collection       string              `json:"collection,omitempty"`
	Filter           json.RawMessage     `json:"filter,omitempty"`
	Projection       json.RawMessage     `json:"projection,omitempty"`
	Sort             json.RawMessage     `json:"sort,omitempty"`
	Collation        json.RawMessage     `json:"collation,omitempty"`
	Hint             json.RawMessage     `json:"hint,omitempty"`
	Skip             int64               `json:"skip,omitempty"`
	Limit            int64               `json:"limit,omitempty"`
	MaxTimeMS        int64               `json:"maxTimeMS,omitempty"`
	Offset           int64               `json:"offset,omitempty"`
	PageSize         int                 `json:"pageSize,omitempty"`
	Pipeline         json.RawMessage     `json:"pipeline,omitempty"`
	Document         json.RawMessage     `json:"document,omitempty"`
	ID               json.RawMessage     `json:"id,omitempty"`
	Update           json.RawMessage     `json:"update,omitempty"`
}

func (r Request) IsWrite() bool {
	switch r.Operation {
	case "insert", "replace", "update", "delete":
		return true
	}
	return false
}

type Result struct {
	RequestID        string            `json:"requestId,omitempty"`
	MatchedTotal     *int64            `json:"matchedTotal,omitempty"`
	AllowedWrites    *[]string         `json:"allowedWrites,omitempty"`
	Names            []string          `json:"names,omitempty"`
	Documents        []json.RawMessage `json:"documents"`
	Total            *int64            `json:"total,omitempty"`
	HasMore          bool              `json:"hasMore"`
	NextOffset       *int64            `json:"nextOffset,omitempty"`
	SkippedOversize  int               `json:"skippedOversize,omitempty"`
	DocumentCount    *int64            `json:"documentCount,omitempty"`
	Indexes          []json.RawMessage `json:"indexes,omitempty"`
	IndexCount       *int64            `json:"indexCount,omitempty"`
	ValidationAction string            `json:"validationAction,omitempty"`
	ValidationLevel  string            `json:"validationLevel,omitempty"`
	Validator        json.RawMessage   `json:"validator,omitempty"`
	Plan             json.RawMessage   `json:"plan,omitempty"`
	ID               json.RawMessage   `json:"id,omitempty"`
	Affected         *int64            `json:"affected,omitempty"`
	Sampled          int               `json:"sampled,omitempty"`
}

type ServiceError struct{ Code, Field, Message string }

func (e *ServiceError) Error() string { return e.Message }

func invalid(field, msg string) error { return &ServiceError{"invalid_" + field, field, msg} }

const maxRows = 50
const maxResponseBytes = 4 << 20
const maxOffset = 1000000
const maxCatalogNames = 10000

// ErrNotExecuted distinguishes local validation from an error returned by MongoDB.
var ErrNotExecuted = errors.New("operation rejected before execution")

func Run(ctx context.Context, client *mongo.Client, r Request) (*Result, error) {
	if err := r.validate(); err != nil {
		return nil, errors.Join(ErrNotExecuted, err)
	}
	budget := 60 * time.Second
	if r.MaxTimeMS > 0 && r.MaxTimeMS < int64(budget/time.Millisecond) {
		budget = time.Duration(r.MaxTimeMS) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	result, err := dispatch(ctx, client, r)
	if err != nil {
		if failure, ok := err.(observerError); ok {
			return nil, failure.error
		}
		// Driver errors (including server-side invalid_id) are mapped below.
		// The catalog size check runs only after the server has answered.
		var local *ServiceError
		if errors.As(err, &local) {
			invalidInput := strings.HasPrefix(local.Code, "invalid_") && local.Field != "catalog"
			if invalidInput || r.RequirePhysical && local.Code == "forbidden" {
				return nil, errors.Join(ErrNotExecuted, err)
			}
		}
		if r.IsWrite() {
			var we mongo.WriteException
			var se mongo.ServerError
			if (errors.As(err, &we) && we.WriteConcernError != nil) ||
				(errors.As(err, &se) && (se.HasErrorCode(64) || se.HasErrorLabel("UnknownTransactionCommitResult"))) {
				return nil, &ServiceError{"write_outcome_unknown", "", "The write outcome is unknown. Refresh the document before submitting another change."}
			}
		}
		return nil, serviceError(err, r.RedactDiagnostic)
	}
	return result, nil
}

func (r Request) validate() error {
	switch r.Operation {
	case "databases", "collections", "metadata", "find", "sample", "aggregate", "preview", "explain", "insert", "replace", "update", "delete":
	default:
		return invalid("operation", "Unsupported MongoDB workspace operation.")
	}
	if r.Operation != "databases" && (r.Database == "" || len(r.Database) > 63 || strings.ContainsAny(r.Database, "/\\. \"$*<>:|?") || strings.IndexFunc(r.Database, unicode.IsControl) >= 0) {
		return invalid("database", "Invalid MongoDB database name.")
	}
	if r.Operation != "databases" && r.Operation != "collections" && (r.Collection == "" || len(r.Database)+len(r.Collection)+1 > 255 || strings.IndexFunc(r.Collection, unicode.IsControl) >= 0 || strings.Contains(r.Collection, "$")) {
		return invalid("collection", "Invalid MongoDB collection name.")
	}
	if r.IsWrite() && (strings.HasPrefix(r.Collection, "system.") || r.Database == "admin" || r.Database == "config" || r.Database == "local") {
		return &ServiceError{"forbidden", "", "System namespaces cannot be edited in the document workspace."}
	}
	if r.PageSize < 0 || r.PageSize > maxRows {
		return invalid("pageSize", "Page size must be between 1 and 50.")
	}
	if r.Offset < 0 || r.Offset > maxOffset {
		return invalid("offset", "Page offset is outside the workspace paging range.")
	}
	if r.Skip < 0 || r.Skip > 1<<53-1 {
		return invalid("skip", "Skip must be a non-negative safe integer.")
	}
	if r.Limit < 0 || r.Limit > 1<<53-1 {
		return invalid("limit", "Limit must be a non-negative safe integer.")
	}
	if r.MaxTimeMS < 0 || r.MaxTimeMS > 1<<31-1 {
		return invalid("maxTimeMS", "Max Time MS is outside the allowed range.")
	}
	return nil
}

func dispatch(ctx context.Context, client *mongo.Client, r Request) (*Result, error) {
	if r.Operation == "databases" {
		names, err := client.ListDatabaseNames(ctx, bson.D{}, options.ListDatabases().SetAuthorizedDatabases(true))
		if err != nil {
			return nil, err
		}
		if len(names) > maxCatalogNames {
			return nil, invalid("catalog", "Too many database names for this workspace.")
		}
		sort.Strings(names)
		return &Result{Names: names}, nil
	}
	db := client.Database(r.Database)
	if r.Operation == "collections" {
		cur, err := db.ListCollections(ctx, bson.D{}, options.ListCollections().SetNameOnly(true).SetAuthorizedCollections(true).SetBatchSize(100))
		if err != nil {
			return nil, err
		}
		defer cur.Close(ctx)
		names := []string{}
		for cur.Next(ctx) {
			if len(names) >= maxCatalogNames {
				return nil, invalid("catalog", "Too many collection names for this workspace.")
			}
			name, ok := cur.Current.Lookup("name").StringValueOK()
			if ok {
				names = append(names, name)
			}
		}
		if err = cur.Err(); err != nil {
			return nil, err
		}
		sort.Strings(names)
		return &Result{Names: names}, nil
	}
	coll := db.Collection(r.Collection)
	if r.RequirePhysical && (len(r.Pipeline) > 0 || !slices.Contains([]string{"find", "sample", "metadata", "explain"}, r.Operation)) {
		return nil, &ServiceError{"forbidden", "", "A UUID-bound read is required."}
	}
	var uuid *bson.Binary
	if r.RequirePhysical || r.Operation == "metadata" {
		specs, err := r.collectionInfo(ctx, coll)
		if err != nil && (r.RequirePhysical || !unauthorized(err)) {
			return nil, err
		}
		if r.RequirePhysical {
			if len(specs) != 1 || specs[0].Type != "collection" || specs[0].UUID == nil || specs[0].UUID.Subtype != 4 || len(specs[0].UUID.Data) != 16 {
				return nil, &ServiceError{"forbidden", "", "Cannot verify a physical collection for this operation."}
			}
			uuid = specs[0].UUID
		}
		if r.Operation == "metadata" {
			var spec *mongo.CollectionSpecification
			if err == nil {
				if len(specs) == 0 {
					return nil, &ServiceError{"not_found", "", "Collection not found."}
				}
				spec = &specs[0]
			}
			return r.collectionMetadata(ctx, coll, spec, uuid)
		}
	}
	switch r.Operation {
	case "find", "sample", "explain", "aggregate", "preview":
		return readOperation(ctx, coll, r, uuid)
	default:
		return writeOne(ctx, coll, r)
	}
}

func serviceError(err error, redact func(string) string) error {
	var own *ServiceError
	if errors.As(err, &own) {
		return own
	}
	if errors.Is(err, context.Canceled) {
		return &ServiceError{"cancelled", "", "MongoDB operation cancelled."}
	}
	var server mongo.ServerError
	if errors.As(err, &server) {
		code, field := "query_failed", ""
		message := server.Error()
		switch {
		case server.HasErrorCode(13), server.HasErrorCode(18):
			return &ServiceError{"forbidden", "", "MongoDB did not authorize this operation."}
		case server.HasErrorCode(361):
			return &ServiceError{"forbidden", "", "The collection changed while its documents were being read."}
		case server.HasErrorCode(26):
			return &ServiceError{"not_found", "", "Collection not found."}
		case server.HasErrorCode(121):
			code, field = "validation_failed", "document"
		case mongo.IsDuplicateKeyError(err):
			code, field = "duplicate_key", "document"
		case server.HasErrorCode(66):
			code, field = "invalid_id", "id"
		case server.HasErrorCode(50), mongo.IsTimeout(err):
			code, field = "timeout", "maxTimeMS"
		// Only attach an input when MongoDB's diagnostic identifies it.
		case strings.Contains(message, "hint provided"), strings.Contains(message, "bad hint"), server.HasErrorCode(27):
			field = "hint"
		case strings.Contains(message, "inclusion projection"), strings.Contains(message, "exclusion projection"):
			field = "projection"
		case strings.Contains(message, "unknown operator:"):
			field = "filter"
		}
		// Remove secrets before slicing so a credential crossing the output boundary cannot leak a prefix.
		if redact != nil {
			message = redact(message)
		}
		const limit = 2048
		if len(message) > limit {
			end := limit - len("…")
			for end > 0 && !utf8.RuneStart(message[end]) {
				end--
			}
			message = message[:end] + "…"
		}
		return &ServiceError{code, field, message}
	}
	if errors.Is(err, context.DeadlineExceeded) || mongo.IsTimeout(err) {
		return &ServiceError{"timeout", "maxTimeMS", "MongoDB operation exceeded its time budget."}
	}
	return &ServiceError{"unavailable", "", "The MongoDB connection is unavailable."}
}
