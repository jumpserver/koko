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

// UploadCommands falls back to Core only for commands known to be missing.
// Callers must account for Stored even when a later write fails.
func UploadCommands(client *service.JMService, store CommandStorage, commands []*model.Command) (CommandUploadResult, error) {
	var result CommandUploadResult
	if len(commands) == 0 {
		return result, nil
	}
	err := store.BulkSave(commands)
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
		err = client.PushSessionCommand(result.Retry)
		if err == nil {
			result.Stored += len(result.Retry)
			result.Retry = nil
		} else if errors.Is(err, service.ErrCommandUnconfirmed) {
			result.Unknown += len(result.Retry)
			result.Retry = nil
		}
	}
	if result.Unknown > 0 && len(result.Retry) == 0 {
		err = service.ErrCommandUnconfirmed
	}
	return result, err
}
