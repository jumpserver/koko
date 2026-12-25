package recorderstorage

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/Azure/azure-storage-blob-go/azblob"

	"github.com/jumpserver/koko/pkg/logger"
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
		return err
	}
	defer file.Close()
	if strings.TrimSpace(a.AccountKey) == "" {
		err = errors.New("azure account key is empty")
		logger.Errorf("Invalid credentials with error: %s", err.Error())
		return err
	}
	credential, err := azblob.NewSharedKeyCredential(a.AccountName, a.AccountKey)
	if err != nil {
		logger.Errorf("Invalid credentials with error: %s", err.Error())
		return err
	}
	if strings.TrimSpace(a.AccountName) == "" || strings.TrimSpace(a.EndpointSuffix) == "" || strings.TrimSpace(a.ContainerName) == "" {
		err = errors.New("azure account name, endpoint suffix, and container name are required")
		logger.Errorf("Invalid azure container URL: %s", err)
		return err
	}
	host := fmt.Sprintf("%s.blob.%s", a.AccountName, a.EndpointSuffix)
	endpoint := fmt.Sprintf("https://%s/%s", host, a.ContainerName)
	URL, err := url.Parse(endpoint)
	if err != nil || URL == nil || URL.Host != host || URL.Hostname() == "" {
		if err == nil {
			err = fmt.Errorf("invalid azure container URL: %q", endpoint)
		}
		logger.Errorf("Invalid azure container URL: %s", err)
		return err
	}
	p := azblob.NewPipeline(credential, azblob.PipelineOptions{})
	containerURL := azblob.NewContainerURL(*URL, p)
	blobURL := containerURL.NewBlockBlobURL(target)

	commonResp, err := azblob.UploadFileToBlockBlob(context.Background(), file, blobURL, azblob.UploadToBlockBlobOptions{
		BlockSize:   4 * 1024 * 1024,
		Parallelism: 16})
	if err != nil {
		logger.Errorf("Azure upload file %s failed: %s", gZipFilePath, err)
		return err
	}
	if commonResp != nil {
		if httpResp := commonResp.Response(); httpResp != nil && httpResp.Body != nil {
			defer httpResp.Body.Close()
		}
	}
	return nil
}

func (a AzureReplayStorage) TypeName() string {
	return "azure"
}
