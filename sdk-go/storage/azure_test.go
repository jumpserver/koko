package storage

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Azure/azure-storage-blob-go/azblob"
)

const (
	testAzureAccount   = "acct"
	testAzureContainer = "replays"
	testAzureSuffix    = "core.windows.net"
	testAzureFileName  = "replay.cast.gz"
)

func TestAzureReplayStorageUploadValidation(t *testing.T) {
	built, err := buildAzureContainerURL(testAzureAccount, testAzureSuffix, testAzureContainer)
	if err != nil {
		t.Fatalf("buildAzureContainerURL() unexpected error = %v", err)
	}
	const wantURL = "https://acct.blob.core.windows.net/replays"
	if built.String() != wantURL {
		t.Fatalf("buildAzureContainerURL() = %q, want %q", built.String(), wantURL)
	}

	replayPath := filepath.Join(t.TempDir(), testAzureFileName)
	if err := os.WriteFile(replayPath, []byte("replay"), 0o600); err != nil {
		t.Fatalf("write test file: %v", err)
	}
	validKey := base64.StdEncoding.EncodeToString([]byte("unit-test-azure-key"))

	cases := []struct {
		name  string
		store AzureReplayStorage
	}{
		{
			name:  "empty account key",
			store: AzureReplayStorage{AccountName: testAzureAccount, AccountKey: "   ", ContainerName: testAzureContainer, EndpointSuffix: testAzureSuffix},
		},
		{
			name:  "invalid base64 account key",
			store: AzureReplayStorage{AccountName: testAzureAccount, AccountKey: "!!!not-base64!!!", ContainerName: testAzureContainer, EndpointSuffix: testAzureSuffix},
		},
		{
			name:  "missing account name",
			store: AzureReplayStorage{AccountKey: validKey, ContainerName: testAzureContainer, EndpointSuffix: testAzureSuffix},
		},
		{
			name:  "missing container name",
			store: AzureReplayStorage{AccountName: testAzureAccount, AccountKey: validKey, EndpointSuffix: testAzureSuffix},
		},
		{
			name:  "container name with query",
			store: AzureReplayStorage{AccountName: testAzureAccount, AccountKey: validKey, ContainerName: "replays?sas=1", EndpointSuffix: testAzureSuffix},
		},
		{
			name:  "container name with slash",
			store: AzureReplayStorage{AccountName: testAzureAccount, AccountKey: validKey, ContainerName: "replays/sub", EndpointSuffix: testAzureSuffix},
		},
		{
			name:  "malformed URL control char",
			store: AzureReplayStorage{AccountName: "acct\x7f", AccountKey: validKey, ContainerName: testAzureContainer, EndpointSuffix: testAzureSuffix},
		},
		{
			name:  "slash in account name",
			store: AzureReplayStorage{AccountName: "acct/evil", AccountKey: validKey, ContainerName: testAzureContainer, EndpointSuffix: testAzureSuffix},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.store.Upload(replayPath, "session.cast.gz"); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestAzureUploadFileToContainerSuccessAndError(t *testing.T) {
	const (
		payload    = "azure-replay-payload"
		blobTarget = "2026-12-28/sess.cast.gz"
	)
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open temp root: %v", err)
	}
	defer root.Close()
	if err = root.WriteFile(testAzureFileName, []byte(payload), 0o600); err != nil {
		t.Fatalf("write test file: %v", err)
	}

	validKey := base64.StdEncoding.EncodeToString([]byte("unit-test-azure-key"))
	credential, err := azblob.NewSharedKeyCredential(testAzureAccount, validKey)
	if err != nil {
		t.Fatalf("NewSharedKeyCredential: %v", err)
	}

	var statusCode atomic.Int32
	statusCode.Store(http.StatusCreated)
	var (
		receivedMethod atomic.Value
		receivedPath   atomic.Value
		receivedAuth   atomic.Value
		receivedBody   atomic.Value
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Errorf("read upload body: %v", readErr)
		}
		receivedMethod.Store(r.Method)
		receivedPath.Store(r.URL.Path)
		receivedAuth.Store(r.Header.Get("Authorization"))
		receivedBody.Store(string(body))
		w.WriteHeader(int(statusCode.Load()))
	}))
	defer server.Close()

	parsedURL, err := url.Parse(server.URL + "/" + testAzureContainer)
	if err != nil {
		t.Fatalf("parse test server url: %v", err)
	}
	pipeline := azblob.NewPipeline(credential, azblob.PipelineOptions{
		Retry: azblob.RetryOptions{MaxTries: 1},
	})
	containerURL := azblob.NewContainerURL(*parsedURL, pipeline)

	file, err := root.Open(testAzureFileName)
	if err != nil {
		t.Fatalf("open test file: %v", err)
	}
	defer file.Close()

	replayPath := filepath.Join(dir, testAzureFileName)
	if err = uploadFileToAzureContainer(context.Background(), file, containerURL, replayPath, blobTarget); err != nil {
		t.Fatalf("expected successful upload, got: %v", err)
	}
	if got, _ := receivedMethod.Load().(string); got != http.MethodPut {
		t.Fatalf("upload method = %q, want %q", got, http.MethodPut)
	}
	if got, _ := receivedPath.Load().(string); got != "/"+testAzureContainer+"/"+blobTarget {
		t.Fatalf("upload path = %q, want %q", got, "/"+testAzureContainer+"/"+blobTarget)
	}
	if got, _ := receivedAuth.Load().(string); got == "" {
		t.Fatal("expected non-empty Authorization header on Azure upload")
	}
	if got, _ := receivedBody.Load().(string); got != payload {
		t.Fatalf("uploaded body = %q, want %q", got, payload)
	}

	statusCode.Store(http.StatusInternalServerError)
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek test file: %v", err)
	}
	if err = uploadFileToAzureContainer(context.Background(), file, containerURL, replayPath, blobTarget); err == nil {
		t.Fatal("expected error when Azure returns HTTP 500")
	}
}
