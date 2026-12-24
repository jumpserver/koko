package session

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/sdk-go/common"
)

const (
	maxPendingReports = 512
	reportBatchLimit  = 10
)

var checkpoints struct {
	dir      string
	started  time.Time
	recovery *os.File
	overflow *os.File
	rescan   bool
	ready    map[string]commandReport
}

// InitCommandReports runs before serving sessions. The heartbeat consumes the
// startup directory once, without treating recovered sessions as online.
func InitCommandReports(dataDir string) {
	dir := filepath.Join(dataDir, "command-counts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		logger.Errorf("Create command count directory: %v", err)
		return
	}
	checkpoints.dir, checkpoints.started = dir, time.Now()
	checkpoints.rescan = true
	recovery, err := os.Open(dir)
	if err != nil {
		logger.Errorf("Open command count directory: %v", err)
		return
	}
	checkpoints.recovery = recovery
}

// SaveCommandAmount replaces one cumulative total per confirmed upload batch.
func SaveCommandAmount(id string, amount int64) {
	if checkpoints.dir == "" || !common.IsUUID(id) {
		return
	}
	if err := writeCheckpoint(filepath.Join(checkpoints.dir, id), []byte(strconv.FormatInt(amount, 10))); err != nil {
		logger.Errorf("Save command count: %v", err)
	}
}

func writeCheckpoint(path string, data []byte) error {
	if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func clearCommandAmount(id string) {
	if checkpoints.dir == "" || !common.IsUUID(id) {
		return
	}
	if err := os.Remove(filepath.Join(checkpoints.dir, id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Errorf("Remove command count: %v", err)
	}
}

// Overflow records only describe the retry. The ordinary checkpoint remains
// the single source of truth for corrections arriving before or during a retry.
type overflowRetry struct {
	End      *common.UTCTime `json:"end,omitempty"`
	Attempts int             `json:"attempts"`
}

func hasOverflow(id string) bool {
	if checkpoints.dir == "" || !common.IsUUID(id) {
		return false
	}
	_, err := os.Stat(filepath.Join(checkpoints.dir, "overflow", id))
	return err == nil
}

func clearOverflow(id string) {
	if err := os.Remove(filepath.Join(checkpoints.dir, "overflow", id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Errorf("Remove command report retry: %v", err)
	}
}

func hasCommandReports() bool {
	return len(pendingReports.items) > 0 || len(checkpoints.ready) > 0 ||
		checkpoints.recovery != nil || checkpoints.overflow != nil || checkpoints.rescan
}

func spillCommandReport(id string, r commandReport) {
	if checkpoints.dir == "" || !common.IsUUID(id) {
		logger.Errorf("Session %s: cannot persist command report overflow", id)
		return
	}
	checkpoints.rescan = true
	if !r.overflow {
		if amount, err := checkpointAmount(id); err != nil || amount < r.amount {
			SaveCommandAmount(id, r.amount)
		}
	} else if r.attempts > 6 {
		// Further attempts have the same retry policy. Do not rewrite on every heartbeat.
		return
	}
	dir := filepath.Join(checkpoints.dir, "overflow")
	data, err := json.Marshal(overflowRetry{End: r.end, Attempts: r.attempts})
	if err == nil {
		err = os.MkdirAll(dir, 0700)
	}
	if err == nil {
		err = writeCheckpoint(filepath.Join(dir, id), data)
	}
	if err != nil {
		logger.Errorf("Save command report retry: %v", err)
	}
}

func checkpointAmount(id string) (int64, error) {
	f, err := os.Open(filepath.Join(checkpoints.dir, id))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 20))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(string(data), 10, 64)
}

func readReportFiles(dir *os.File, limit int) ([]os.DirEntry, *os.File) {
	if dir == nil {
		return nil, nil
	}
	entries, err := dir.ReadDir(limit)
	if err != nil || len(entries) < limit {
		if err != nil && !errors.Is(err, io.EOF) {
			logger.Errorf("Read command count directory: %v", err)
		}
		_ = dir.Close()
		dir = nil
	}
	return entries, dir
}

// Share one budget between memory and disk. ReadDir advances the cursor, so
// keep unsent disk entries ready if a Core outage interrupts the batch.
func nextCommandReports() map[string]commandReport {
	if len(checkpoints.ready) == 0 {
		checkpoints.ready = make(map[string]commandReport)
		loadCommandReports(checkpoints.ready, reportBatchLimit-min(len(pendingReports.items), reportBatchLimit/2))
	}
	batch := maps.Clone(checkpoints.ready)
	for id, report := range pendingReports.items {
		if len(batch) >= reportBatchLimit {
			break
		}
		batch[id] = report
	}
	return batch
}

// Called with pendingReports locked.
func loadCommandReports(batch map[string]commandReport, batchLimit int) {
	if checkpoints.rescan && checkpoints.overflow == nil {
		dir, err := os.Open(filepath.Join(checkpoints.dir, "overflow"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			logger.Errorf("Open command report retries: %v", err)
		} else {
			checkpoints.overflow, checkpoints.rescan = dir, false
		}
	}
	limit := batchLimit
	if checkpoints.overflow != nil {
		limit /= 2
	}
	var entries []os.DirEntry
	entries, checkpoints.recovery = readReportFiles(checkpoints.recovery, limit)
	for _, entry := range entries {
		id := entry.Name()
		if !entry.Type().IsRegular() || !common.IsUUID(id) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(checkpoints.started) || hasOverflow(id) {
			continue
		}
		if amount, err := checkpointAmount(id); err == nil && amount > 0 {
			batch[id] = commandReport{amount: amount}
		}
	}
	entries, checkpoints.overflow = readReportFiles(checkpoints.overflow, batchLimit-len(entries))
	for _, entry := range entries {
		id := entry.Name()
		if !entry.Type().IsRegular() || !common.IsUUID(id) {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Size() > 128 {
			continue
		}
		var retry overflowRetry
		data, err := os.ReadFile(filepath.Join(checkpoints.dir, "overflow", id))
		if err != nil || json.Unmarshal(data, &retry) != nil {
			continue
		}
		if amount, err := checkpointAmount(id); err == nil && amount >= 0 {
			batch[id] = commandReport{end: retry.End, attempts: retry.Attempts, amount: amount, overflow: true}
		}
	}
}
