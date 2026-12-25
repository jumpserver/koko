package recorderstorage

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestAzureReplayStorageUploadValidation(t *testing.T) {
	replayPath := filepath.Join(t.TempDir(), "replay.cast.gz")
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
			store: AzureReplayStorage{AccountName: "acct", AccountKey: "   ", ContainerName: "replays", EndpointSuffix: "core.windows.net"},
		},
		{
			name:  "invalid base64 account key",
			store: AzureReplayStorage{AccountName: "acct", AccountKey: "!!!not-base64!!!", ContainerName: "replays", EndpointSuffix: "core.windows.net"},
		},
		{
			name:  "missing container name",
			store: AzureReplayStorage{AccountName: "acct", AccountKey: validKey, EndpointSuffix: "core.windows.net"},
		},
		{
			name:  "malformed URL control char",
			store: AzureReplayStorage{AccountName: "acct\x7f", AccountKey: validKey, ContainerName: "replays", EndpointSuffix: "core.windows.net"},
		},
		{
			name:  "slash in account name",
			store: AzureReplayStorage{AccountName: "acct/evil", AccountKey: validKey, ContainerName: "replays", EndpointSuffix: "core.windows.net"},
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
