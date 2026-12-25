//go:build !windows

package koko

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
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
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf(
				"data directory %s is already locked by another KoKo instance; use per-pod storage (StatefulSet) or set ISOLATE_INSTANCE_DATA=true",
				dataDir,
			)
		}
		return nil, fmt.Errorf("lock data directory %s: %w", lockPath, err)
	}
	return func() error {
		unlockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		closeErr := file.Close()
		return errors.Join(unlockErr, closeErr)
	}, nil
}
