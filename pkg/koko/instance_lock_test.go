package koko

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAcquireDataDirLockRejectsConcurrentHolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	release, err := acquireDataDirLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acquireDataDirLock(dir); err == nil || !strings.Contains(err.Error(), "already locked") {
		t.Fatalf("expected locked error, got %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	release, err = acquireDataDirLock(dir)
	if err != nil {
		t.Fatalf("expected re-acquire to succeed: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}
