// Package commandcontrol connects a managed database client to its session's
// authorization and audit policy. Each connection serves one client.
package commandcontrol

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

type CommandKind string

const (
	KindSQL            CommandKind = "sql"
	KindMongoDB        CommandKind = "mongodb"
	KindMongoOperation CommandKind = "mongodb-operation"
	KindRedis          CommandKind = "redis"
	KindRedisOperation CommandKind = "redis-operation"
	KindMeta           CommandKind = "meta"
)

const MaxCommandBytes = 64 << 10
const MaxSummaryBytes = 512
const BlockedMongoOperation = "[MongoDB operation rejected locally]"

type Request struct {
	ID       uint64
	ParentID uint64 // Assigned by the transport for a database operation within a submitted statement.
	Kind     CommandKind
	Command  string
	Raw      string // Original input, or a static audit label for a nested database operation.
	// Oversized reports a rejected input whose complete text cannot fit.
	// Native policies must deny it; neither Command nor Raw can carry a prefix.
	Oversized bool
	Blocked   bool // A locally rejected operation carries only its fixed audit marker.
}

// LocalRejection constructs an audit request without carrying user-supplied arguments.
func LocalRejection(kind CommandKind) Request {
	var label string
	switch kind {
	case KindMeta:
		label = "[SQL client command rejected locally]"
	case KindSQL:
		label = "[SQL execution mode rejected locally]"
	case KindRedis:
		label = "[Redis credential command rejected locally]"
	case KindMongoDB:
		label = "[restricted MongoDB command]"
	case KindMongoOperation:
		label = BlockedMongoOperation
	}
	return Request{Kind: kind, Command: label, Blocked: true}
}

func validParent(kind, parent CommandKind) bool {
	switch kind {
	case KindMongoOperation:
		return parent == KindMongoDB
	case KindRedisOperation:
		return parent == KindRedis
	default:
		return parent == ""
	}
}

func (r Request) validate() error {
	switch r.Kind {
	case KindSQL, KindMongoDB, KindMongoOperation, KindRedis, KindRedisOperation, KindMeta:
	default:
		return errors.New("unsupported command kind")
	}
	if r.Blocked && (r.Command != LocalRejection(r.Kind).Command || r.Raw != "" || r.Oversized) {
		return errors.New("invalid locally rejected operation")
	}
	if r.Oversized {
		if r.Command != "" || r.Raw != "" {
			return errors.New("oversized request contains command text")
		}
		return nil
	}
	if r.Command == "" || len(r.Command) > MaxCommandBytes || len(r.Raw) > MaxCommandBytes {
		return errors.New("invalid command length")
	}
	if !utf8.ValidString(r.Command) || !utf8.ValidString(r.Raw) {
		return errors.New("command is not valid UTF-8")
	}
	return nil
}

type Action string

const (
	Allow  Action = "allow"
	Deny   Action = "deny"
	Cancel Action = "cancel"
	Abort  Action = "abort"
)

type Decision struct {
	// A reviewed denial or cancellation discards editor input through this byte offset.
	InputOffset uint64
	ID          uint64
	Action      Action
	Message     string
	Notice      bool // Message is ready for terminal display instead of an error detail.
}

// DenialNotice carries a safe terminal message separately from the error used for logging.
type DenialNotice string

func (DenialNotice) Error() string { return ErrDenied.Error() }
func (DenialNotice) Unwrap() error { return ErrDenied }

type ExecutionStatus string

const (
	Queued    ExecutionStatus = "queued"
	Succeeded ExecutionStatus = "succeeded"
	Failed    ExecutionStatus = "failed"
	Denied    ExecutionStatus = "denied"
	Canceled  ExecutionStatus = "canceled"
	Unknown   ExecutionStatus = "unknown"
)

// Result deliberately excludes query rows, driver errors and credentials.
type Result struct {
	ID           uint64
	Status       ExecutionStatus
	Summary      string
	SettledBy    uint64 // Terminal Redis request ID for a previously queued command. Zero on session close.
	Duration     time.Duration
	RowsAffected *int64
	RowsReturned *int64
}

type countsKey struct{}

type rowCounts struct {
	affected    atomic.Pointer[int64]
	returned    atomic.Pointer[int64]
	summary     atomic.Pointer[string]
	transaction atomic.Pointer[redisOutcome]
}

// SetSummary records bounded execution metadata. Callers must omit result rows and credentials.
func SetSummary(ctx context.Context, summary string) {
	if counts, ok := ctx.Value(countsKey{}).(*rowCounts); ok {
		var b strings.Builder
		for _, r := range summary {
			if unicode.IsControl(r) && r != '\n' && r != '\t' {
				r = ' '
			}
			if b.Len()+utf8.RuneLen(r) > MaxSummaryBytes {
				break
			}
			b.WriteRune(r)
		}
		value := b.String()
		counts.summary.Store(&value)
	}
}

type redisOutcome struct {
	status ExecutionStatus
	items  []ExecutionStatus
}

// RedisTransaction records QUEUED or the outcome of EXEC, including each
// top-level reply in queue order. It never contains Redis keys or values.
func RedisTransaction(ctx context.Context, status ExecutionStatus, items []ExecutionStatus) {
	if counts, ok := ctx.Value(countsKey{}).(*rowCounts); ok {
		counts.transaction.Store(&redisOutcome{status, items})
	}
}

// RowsAffected records the driver-provided count for the current execution.
func RowsAffected(ctx context.Context, n int64) {
	if counts, ok := ctx.Value(countsKey{}).(*rowCounts); ok && n >= 0 {
		counts.affected.Store(&n)
	}
}

// RowsReturned records the number of rows read by the current execution.
func RowsReturned(ctx context.Context, n int64) {
	if counts, ok := ctx.Value(countsKey{}).(*rowCounts); ok && n >= 0 {
		counts.returned.Store(&n)
	}
}

// Controller is scoped to a single session. Serve serializes callbacks and
// settles every accepted Request, including when the client exits. Authorize
// must return when its context is canceled.
type Controller interface {
	Authorize(context.Context, Request) (Decision, error)
	Report(context.Context, Result) error
}

var (
	ErrOutcomeUnknown  = errors.New("database command outcome unknown")
	ErrCommandCanceled = errors.New("command approval canceled")
	ErrDenied          = errors.New("command authorization denied")
	ErrBusy            = errors.New("command already in progress")
	ErrSessionCanceled = errors.New("command approval canceled; database session closed")
)
