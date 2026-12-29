package storage

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/Azure/azure-storage-blob-go/azblob"

	"github.com/jumpserver/koko/sdk-go/logger"
)

type AzureReplayStorage struct {
	AccountName    string
	AccountKey     string
	ContainerName  string
	EndpointSuffix string
}

func buildAzureContainerURL(accountName, endpointSuffix, containerName string) (*url.URL, error) {
	if accountName == "" || endpointSuffix == "" || containerName == "" {
		return nil, errors.New("azure account name, endpoint suffix, and container name are required")
	}
	if strings.ContainsAny(containerName, "/?#\\") || containerName == "." || containerName == ".." {
		return nil, fmt.Errorf("invalid azure container name: %q", containerName)
	}
	host := fmt.Sprintf("%s.blob.%s", accountName, endpointSuffix)
	endpoint := fmt.Sprintf("https://%s/%s", host, containerName)
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	if parsed == nil || parsed.Host != host || parsed.Hostname() == "" {
		return nil, fmt.Errorf("invalid azure container URL: %q", endpoint)
	}
	if parsed.Path != "/"+containerName || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("invalid azure container URL: %q", endpoint)
	}
	return parsed, nil
}

func uploadFileToAzureContainer(
	ctx context.Context,
	file *os.File,
	containerURL azblob.ContainerURL,
	gZipFilePath, target string,
) error {
	blobURL := containerURL.NewBlockBlobURL(target)
	commonResp, err := azblob.UploadFileToBlockBlob(ctx, file, blobURL, azblob.UploadToBlockBlobOptions{
		BlockSize:   4 * 1024 * 1024,
		Parallelism: 16,
	})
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

func (a AzureReplayStorage) Upload(gZipFilePath, target string) error {
	file, err := os.Open(gZipFilePath)
	if err != nil {
		return err
	}
	defer file.Close()

	accountName := strings.TrimSpace(a.AccountName)
	accountKey := strings.TrimSpace(a.AccountKey)
	endpointSuffix := strings.TrimSpace(a.EndpointSuffix)
	containerName := strings.TrimSpace(a.ContainerName)

	if accountKey == "" {
		err = errors.New("azure account key is empty")
		logger.Errorf("Invalid credentials with error: %s", err.Error())
		return err
	}
	containerEndpoint, err := buildAzureContainerURL(accountName, endpointSuffix, containerName)
	if err != nil {
		logger.Errorf("Invalid azure container URL: %s", err)
		return err
	}
	credential, err := azblob.NewSharedKeyCredential(accountName, accountKey)
	if err != nil {
		logger.Errorf("Invalid credentials with error: %s", err.Error())
		return err
	}
	p := azblob.NewPipeline(credential, azblob.PipelineOptions{})
	containerURL := azblob.NewContainerURL(*containerEndpoint, p)
	return uploadFileToAzureContainer(context.Background(), file, containerURL, gZipFilePath, target)
}

func (a AzureReplayStorage) TypeName() string {
	return "azure"
}
