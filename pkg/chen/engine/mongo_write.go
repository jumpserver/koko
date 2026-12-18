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

// Must be called after live grant and command-policy checks, including when
// replaying a receipt. The owner executes the driver call exactly once.
func (s *session) mongoWriteOnce(ctx context.Context, key string, hash [32]byte, run func() (*mongoservice.Result, error)) (*mongoservice.Result, error) {
	if key == "" {
		res, err := run()
		return res, mongoWriteError(err)
	}
	s.mu.Lock()
	now := time.Now()
	var expires time.Time
	// Browser keys carry their creation time, so an expired retry can never
	// become a fresh write after eviction. Legacy opaque keys last the session.
	if stamp, _, ok := strings.Cut(key, "-"); ok && len(stamp) == 13 {
		if ms, parseErr := strconv.ParseInt(stamp, 10, 64); parseErr == nil {
			created := time.UnixMilli(ms)
			expires = created.Add(mongoWriteRetention)
			if !now.Before(expires) || created.After(now.Add(5*time.Minute)) {
				s.mu.Unlock()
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
		defer s.mu.Unlock()
		switch {
		case receipt.hash != hash:
			return nil, &mongoservice.ServiceError{Code: "idempotency_conflict", Message: "This request ID belongs to different write content."}
		case receipt.completed.IsZero():
			return nil, &mongoservice.ServiceError{Code: "write_in_progress", Message: "This write is still in progress. Retry with the same request ID."}
		default:
			return receipt.result, receipt.err
		}
	}
	if len(s.mongoWrites) >= maxMongoWriteReceipts {
		s.mu.Unlock()
		return nil, &mongoservice.ServiceError{Code: "write_receipt_limit", Message: "The session write receipt budget is full. Retry later or open a new session."}
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	receipt := &mongoWriteReceipt{hash: hash, expires: expires}
	s.mongoWrites[key] = receipt
	s.mu.Unlock()

	result, err := run()
	if result != nil {
		result.RequestID = key
	}
	err = mongoWriteError(err)
	s.mu.Lock()
	receipt.completed, receipt.result, receipt.err = time.Now(), result, err
	if result != nil && len(result.ID) > maxMongoReceiptID {
		// Retain the fact that the operation committed, without allowing large
		// BSON identifiers to exhaust the session's receipt budget.
		receipt.result = nil
		receipt.err = &mongoservice.ServiceError{Code: "write_committed", Message: "The write was applied. Refresh to see the saved document."}
	}
	s.mu.Unlock()
	return result, err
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
