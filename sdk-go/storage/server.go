package storage

import (
	"errors"
	"net/http"
	"path"
	"path/filepath"
	"strings"

	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

type ServerStorage struct {
	StorageType string
	JmsService  *service.JMService
}

type FTPServerStorage struct {
	StorageType string
	JmsService  *service.JMService
}

func (s FTPServerStorage) Upload(filePath, target string) (err error) {
	// model/audit.go:25  strings.Join([]string{FtpTargetPrefix, today, f.ID}, "/")
	ftpId := path.Base(target)
	return s.JmsService.UploadFTPFile(ftpId, filePath)
}

func (s FTPServerStorage) TypeName() string {
	return s.StorageType
}

func (s ServerStorage) BulkSave(commands []*model.Command) (err error) {
	return s.JmsService.PushSessionCommand(commands)
}

// CommandEvent keeps one ID for each execution across upload retries.
type CommandEvent struct {
	*model.Command
	ID string `json:"id"`
}

type CommandReceiptStorage struct {
	client *service.JMService
}

func NewCommandReceiptStorage(api *service.JMService) *CommandReceiptStorage {
	// Isolate the audit header while reusing the component's connection pool.
	client := api.WithResponse(nil)
	client.SetHeader("X-JMS-Audit-Protocol", "1")
	return &CommandReceiptStorage{client: client}
}

func (s *CommandReceiptStorage) Save(events []CommandEvent) (bool, error) {
	var receipt struct {
		Protocol    int      `json:"audit_protocol"`
		Routing     string   `json:"routing"`
		EventIDs    []string `json:"event_ids"`
		Disposition string   `json:"disposition"`
		Storage     struct {
			Type string `json:"type"`
		} `json:"storage"`
	}
	response, err := s.client.Call(http.MethodPost, service.SessionCommandURL, events, &receipt)
	if response != nil && response.StatusCode == http.StatusBadRequest &&
		response.Request != nil && response.Request.Response == nil {
		return false, service.ErrCommandRejected
	}
	if err != nil || response == nil || response.StatusCode != http.StatusCreated ||
		response.Request == nil || response.Request.Response != nil {
		// The SDK error can include the full response, which may echo the command.
		return false, errors.New("command upload did not return an audit receipt")
	}
	stored := receipt.Disposition == "stored" && receipt.Storage.Type != "" && receipt.Storage.Type != "null"
	disabled := receipt.Disposition == "disabled" && receipt.Storage.Type == "null"
	if receipt.Protocol != 1 || receipt.Routing != "component" || !(stored || disabled) || len(receipt.EventIDs) != len(events) {
		return false, errors.New("invalid command audit receipt")
	}
	for i, event := range events {
		if receipt.EventIDs[i] != event.ID {
			return false, errors.New("command audit receipt event ID mismatch")
		}
	}
	return stored, nil
}

// SaveBatch isolates a bad record only after Core rejects the batch. A lost
// receipt must retry the same event IDs, without replaying a confirmed prefix.
func (s *CommandReceiptStorage) SaveBatch(events []CommandEvent) (stored int, retry []CommandEvent, err error) {
	ok, err := s.Save(events)
	if ok {
		return len(events), events[:0], nil
	}
	if err == nil {
		return 0, events[:0], nil
	}
	if errors.Is(err, service.ErrCommandRejected) && len(events) > 1 {
		return retryRejected(events, s.Save)
	}
	return 0, events, err
}

func (s ServerStorage) Upload(gZipFilePath, target string) (err error) {
	sessionID := strings.Split(filepath.Base(gZipFilePath), ".")[0]
	version := model.ParseReplayVersion(gZipFilePath, model.Version3)
	return s.JmsService.UploadReplay(sessionID, gZipFilePath, version)
}

func (s ServerStorage) TypeName() string {
	return s.StorageType
}
