package engine

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jumpserver/koko/pkg/chen/mongoservice"
)

// Receipts belong to one live session. Keep every admitted key for the retry
// window; capacity pressure rejects a new write instead of evicting a recent
// receipt and accidentally applying its retry twice.
const mongoWriteRetention = 30 * time.Minute
const maxMongoWriteReceipts = 1024
const maxMongoReceiptID = 4096

type mongoWriteReceipt struct {
	hash      [32]byte
	expires   time.Time
	completed time.Time
	result    *mongoservice.Result
	err       error
}

func unknownMongoWrite() error {
	return &mongoservice.ServiceError{Code: "write_outcome_unknown", Message: "The write outcome is unknown. Refresh the document before submitting another change."}
}

// Reserve only after live policy checks. A non-nil receipt denotes a retry,
// including a request still in flight or a previously failed write.
func (s *session) reserveMongoWrite(ctx context.Context, key string, hash [32]byte) (*mongoWriteReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var expires time.Time
	// Browser keys carry their creation time, so an expired retry can never
	// become a fresh write after eviction. Legacy opaque keys last the session.
	if stamp, _, ok := strings.Cut(key, "-"); ok && len(stamp) == 13 {
		if ms, parseErr := strconv.ParseInt(stamp, 10, 64); parseErr == nil {
			created := time.UnixMilli(ms)
			expires = created.Add(mongoWriteRetention)
			if !now.Before(expires) || created.After(now.Add(5*time.Minute)) {
				return nil, &mongoservice.ServiceError{Code: "write_request_expired", Message: "This request ID is outside the retry window. Verify the document before creating a new write."}
			}
		}
	}
	if s.mongoWrites == nil {
		s.mongoWrites = make(map[string]*mongoWriteReceipt)
	}
	for id, previous := range s.mongoWrites {
		if !previous.completed.IsZero() && !previous.expires.IsZero() && !now.Before(previous.expires) {
			delete(s.mongoWrites, id)
		}
	}
	if receipt := s.mongoWrites[key]; receipt != nil {
		switch {
		case receipt.hash != hash:
			return nil, &mongoservice.ServiceError{Code: "idempotency_conflict", Message: "This request ID belongs to different write content."}
		case receipt.completed.IsZero():
			return receipt, &mongoservice.ServiceError{Code: "write_in_progress", Message: "This write is still in progress. Retry with the same request ID."}
		default:
			return receipt, receipt.err
		}
	}
	if len(s.mongoWrites) >= maxMongoWriteReceipts {
		return nil, &mongoservice.ServiceError{Code: "write_receipt_limit", Message: "The session write receipt budget is full. Retry later or open a new session."}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mongoWrites[key] = &mongoWriteReceipt{hash: hash, expires: expires}
	return nil, nil
}

// Publish the receipt only after final audit. A failed preflight can be
// retried, but a dispatched write must never be sent again.
func (s *session) finishMongoWrite(key string, dispatched bool, result *mongoservice.Result, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !dispatched {
		delete(s.mongoWrites, key)
		return
	}
	receipt := s.mongoWrites[key]
	receipt.completed, receipt.result, receipt.err = time.Now(), result, err
	if result != nil && len(result.ID) > maxMongoReceiptID {
		// Retain the fact that the operation committed, without allowing large
		// BSON identifiers to exhaust the session's receipt budget.
		receipt.result = nil
		receipt.err = &mongoservice.ServiceError{Code: "write_committed", Message: "The write was applied. Refresh to see the saved document."}
	}
}

func mongoWriteError(err error) error {
	if err == nil {
		return nil
	}
	var service *mongoservice.ServiceError
	if errors.As(err, &service) {
		switch service.Code {
		case "timeout", "cancelled", "unavailable":
			return unknownMongoWrite()
		}
	} else if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return unknownMongoWrite()
	}
	return err
}
