package recorderstorage

import (
	"errors"
	"net/http"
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
	id := strings.Split(filepath.Base(filePath), ".")[0]
	return s.JmsService.UploadFTPFile(id, filePath)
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
	client := api.Copy()
	client.SetHeader("X-JMS-Audit-Protocol", "1")
	return &CommandReceiptStorage{client: client}
}

func (s *CommandReceiptStorage) Save(events []CommandEvent) error {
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
	if err != nil || response.StatusCode != http.StatusCreated {
		// The SDK error can include the full response, which may echo the command.
		return errors.New("command upload did not return an audit receipt")
	}
	stored := receipt.Disposition == "stored" && receipt.Storage.Type != "" && receipt.Storage.Type != "null"
	disabled := receipt.Disposition == "disabled" && receipt.Storage.Type == "null"
	if receipt.Protocol != 1 || receipt.Routing != "component" || !(stored || disabled) || len(receipt.EventIDs) != len(events) {
		return errors.New("invalid command audit receipt")
	}
	for i, event := range events {
		if receipt.EventIDs[i] != event.ID {
			return errors.New("command audit receipt event ID mismatch")
		}
	}
	return nil
}

func (s ServerStorage) Upload(gZipFilePath, target string) (err error) {
	sessionID := strings.Split(filepath.Base(gZipFilePath), ".")[0]
	// The SDK recognizes .cast.gz as V3, including numbered V5 cast parts.
	if strings.HasSuffix(gZipFilePath, ".part.cast.gz") {
		return s.JmsService.UploadReplay(sessionID, gZipFilePath, model.Version5)
	}
	return s.JmsService.Upload(sessionID, gZipFilePath)
}

func (s ServerStorage) TypeName() string {
	return s.StorageType
}
