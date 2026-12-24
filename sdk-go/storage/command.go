package storage

import (
	"errors"
	"fmt"

	"github.com/jumpserver/koko/sdk-go/logger"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

// CommandUploadResult describes one batch, not the cumulative session count.
// Only Retry is safe to resubmit. Unknown writes may already be in storage.
type CommandUploadResult struct {
	Stored  int
	Retry   []*model.Command
	Unknown int
}

// PartialBulkError keeps only explicit rejections and unsent commands eligible
// for fallback. Other unconfirmed records may already have been stored.
type PartialBulkError struct {
	Stored int
	Failed []*model.Command
}

func (e *PartialBulkError) Error() string {
	return fmt.Sprintf("command batch incomplete: %d stored, %d failed or unsent", e.Stored, len(e.Failed))
}

// Core validates the whole batch before writing. Isolate invalid records, but
// stop on the first transport failure and keep the remaining commands in order.
func retryRejected[T any](batch []T, save func([]T) (bool, error)) (stored int, retry []T, err error) {
	for i := range batch {
		ok, err := save(batch[i : i+1])
		switch {
		case errors.Is(err, service.ErrCommandRejected):
			logger.Errorf("Core rejected command %d of %d", i+1, len(batch))
		case err != nil:
			return stored, batch[i:], err
		case ok:
			stored++
		}
	}
	return stored, batch[:0], nil
}

// UploadCommands falls back to Core only for commands known to be missing.
// Callers must account for Stored even when a later write fails.
func UploadCommands(client *service.JMService, store CommandStorage, commands []*model.Command) (CommandUploadResult, error) {
	var result CommandUploadResult
	if len(commands) == 0 {
		return result, nil
	}
	save := store.BulkSave
	err := save(commands)
	if err == nil {
		if store.TypeName() != "null" {
			result.Stored = len(commands)
		}
		return result, nil
	}
	var partial *PartialBulkError
	switch {
	case errors.As(err, &partial):
		result.Stored, result.Retry = partial.Stored, partial.Failed
		result.Unknown = len(commands) - result.Stored - len(result.Retry)
	case errors.Is(err, service.ErrCommandUnconfirmed):
		result.Unknown = len(commands)
	default:
		result.Retry = commands
	}
	if store.TypeName() != "server" && len(result.Retry) > 0 && client != nil {
		logger.Warnf("Command storage %s failed, falling back to Core for %d commands", store.TypeName(), len(result.Retry))
		save = client.PushSessionCommand
		err = save(result.Retry)
		if err == nil {
			result.Stored += len(result.Retry)
			result.Retry = nil
		} else if errors.Is(err, service.ErrCommandUnconfirmed) {
			result.Unknown += len(result.Retry)
			result.Retry = nil
		}
	}
	if errors.Is(err, service.ErrCommandRejected) && len(result.Retry) > 1 {
		var stored int
		stored, result.Retry, err = retryRejected(result.Retry, func(one []*model.Command) (bool, error) {
			err := save(one)
			return err == nil, err
		})
		result.Stored += stored
		if errors.Is(err, service.ErrCommandUnconfirmed) {
			// This endpoint has no event IDs. Only the unsent tail is safe to retry.
			result.Unknown++
			result.Retry = result.Retry[1:]
		}
	}
	if result.Unknown > 0 && len(result.Retry) == 0 {
		err = service.ErrCommandUnconfirmed
	}
	return result, err
}
