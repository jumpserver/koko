package storage

import (
	"context"
	"fmt"
	"net/url"
	"os"

	"github.com/Azure/azure-storage-blob-go/azblob"
	"github.com/jumpserver/koko/sdk-go/logger"
)

type AzureReplayStorage struct {
	AccountName    string
	AccountKey     string
	ContainerName  string
	EndpointSuffix string
}

func (a AzureReplayStorage) Upload(gZipFilePath, target string) (err error) {
	file, err := os.Open(gZipFilePath)
	if err != nil {
		return
	}
	defer file.Close()
	credential, err := azblob.NewSharedKeyCredential(a.AccountName, a.AccountKey)
	if err != nil {
		logger.Errorf("Invalid credentials with error: %s", err.Error())
		return err
	}
	endpoint := fmt.Sprintf("https://%s.blob.%s/%s", a.AccountName, a.EndpointSuffix, a.ContainerName)
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("invalid Azure replay endpoint: %w", err)
	}
	p := azblob.NewPipeline(credential, azblob.PipelineOptions{})
	containerURL := azblob.NewContainerURL(*parsed, p)
	blobURL := containerURL.NewBlockBlobURL(target)

	commonResp, err := azblob.UploadFileToBlockBlob(context.TODO(), file, blobURL, azblob.UploadToBlockBlobOptions{
		BlockSize:   4 * 1024 * 1024,
		Parallelism: 16})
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
