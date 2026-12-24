package storage

import (
	"github.com/jumpserver/koko/sdk-go/logger"
	"github.com/jumpserver/koko/sdk-go/model"
)

func NewNullStorage() (storage NullStorage) {
	storage = NullStorage{}
	return
}

type NullStorage struct {
}

func (f NullStorage) BulkSave(commands []*model.Command) (err error) {
	logger.Infof("Null storage discarded %d commands", len(commands))
	return
}

func (f NullStorage) Upload(gZipFile, target string) (err error) {
	return
}

func (f NullStorage) TypeName() string {
	return "null"
}
