//go:build windows

package koko

import (
	"fmt"
	"os"
	"path/filepath"
)

func acquireDataDirLock(dataDir string) (func() error, error) {
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, fmt.Errorf("create data directory %s: %w", dataDir, err)
	}
	lockPath := filepath.Join(dataDir, ".koko.lock")
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open data directory lock %s: %w", lockPath, err)
	}
	return file.Close, nil
}
