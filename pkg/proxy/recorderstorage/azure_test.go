package recorderstorage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAzureReplayStorageDelegatesValidationAndTypeName(t *testing.T) {
	replayPath := filepath.Join(t.TempDir(), "replay.cast.gz")
	if err := os.WriteFile(replayPath, []byte("replay"), 0o600); err != nil {
		t.Fatalf("write test file: %v", err)
	}

	store := AzureReplayStorage{
		AccountName:    "acct",
		AccountKey:     "!!!not-base64!!!",
		ContainerName:  "replays",
		EndpointSuffix: "core.windows.net",
	}
	if store.TypeName() != "azure" {
		t.Fatalf("TypeName() = %q, want %q", store.TypeName(), "azure")
	}
	if err := store.Upload(replayPath, "session.cast.gz"); err == nil {
		t.Fatal("expected invalid Azure credentials error to be returned")
	}
}
