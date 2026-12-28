package recorderstorage

import (
	"github.com/jumpserver/koko/pkg/logger"
	sdkstorage "github.com/jumpserver/koko/sdk-go/storage"
)

type AzureReplayStorage struct {
	AccountName    string
	AccountKey     string
	ContainerName  string
	EndpointSuffix string
}

func (a AzureReplayStorage) Upload(gZipFilePath, target string) error {
	store := sdkstorage.AzureReplayStorage{
		AccountName:    a.AccountName,
		AccountKey:     a.AccountKey,
		ContainerName:  a.ContainerName,
		EndpointSuffix: a.EndpointSuffix,
	}
	if err := store.Upload(gZipFilePath, target); err != nil {
		logger.Errorf("Azure upload file %s failed: %s", gZipFilePath, err)
		return err
	}
	return nil
}

func (a AzureReplayStorage) TypeName() string {
	return "azure"
}
