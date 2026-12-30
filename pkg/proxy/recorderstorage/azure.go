package recorderstorage

import (
	"context"
	"fmt"
	"net/url"
	"os"

	"github.com/Azure/azure-storage-blob-go/azblob"

	"github.com/jumpserver/koko/pkg/logger"
)

type AzureReplayStorage struct {
	AccountName    string
	AccountKey     string
	ContainerName  string
	EndpointSuffix string
}

var azureClients clientCache[AzureReplayStorage, azblob.ContainerURL]

func (a AzureReplayStorage) Upload(gZipFilePath, target string) (err error) {
	file, err := os.Open(gZipFilePath)
	if err != nil {
		return
	}
	defer file.Close()
	containerURL, err := azureClients.get(a, func() (*azblob.ContainerURL, error) {
		credential, err := azblob.NewSharedKeyCredential(a.AccountName, a.AccountKey)
		if err != nil {
			return nil, err
		}
		p := azblob.NewPipeline(credential, azblob.PipelineOptions{})
		endpoint := fmt.Sprintf("https://%s.blob.%s/%s", a.AccountName, a.EndpointSuffix, a.ContainerName)
		URL, err := url.Parse(endpoint)
		if err != nil {
			return nil, err
		}
		container := azblob.NewContainerURL(*URL, p)
		return &container, nil
	})
	if err != nil {
		return err
	}
	blobURL := containerURL.NewBlockBlobURL(target)

	commonResp, err := azblob.UploadFileToBlockBlob(context.TODO(), file, blobURL, azblob.UploadToBlockBlobOptions{
		BlockSize:   4 * 1024 * 1024,
		Parallelism: 4})
	if err != nil {
		logger.Errorf("Azure upload file %s failed: %s", gZipFilePath, err)
		return err
	}
	if httpResp := commonResp.Response(); httpResp != nil {
		defer httpResp.Body.Close()
	}
	return
}

func (a AzureReplayStorage) TypeName() string {
	return "azure"
}
