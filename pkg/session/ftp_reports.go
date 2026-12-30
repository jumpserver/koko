package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

const ftpBatchSize = 32

var (
	ftpReports atomic.Pointer[ftpOutbox]
	ftpBucket  = []byte("operations")
)

type ftpOutbox struct {
	db    *bolt.DB
	api   *service.JMService
	wake  chan struct{}
	after string

	confirmed atomic.Pointer[ftpConfirmation]
	cleanup   chan ftpCleanup
}

// Only the latest batch can still be awaiting local cleanup.
type ftpConfirmation struct {
	ids    []string
	next   chan struct{}
	urgent chan struct{}
}

func newFTPConfirmation() *ftpConfirmation {
	return &ftpConfirmation{next: make(chan struct{}), urgent: make(chan struct{}, 1)}
}

type ftpCleanup struct {
	ids  []string
	done chan error
}

func (c ftpCleanup) apply(tx *bolt.Tx) error {
	b := tx.Bucket(ftpBucket)
	for _, id := range c.ids {
		if err := b.Delete([]byte(id)); err != nil {
			return err
		}
	}
	return nil
}

// StartFTPReports runs before listeners start. Only metadata is journaled, never
// credentials or file contents. The commit precedes transfer completion.
func StartFTPReports(ctx context.Context, dir string, api *service.JMService) func() {
	q, err := openFTPOutbox(dir, api)
	if err != nil {
		logger.Errorf("Open FTP audit queue, using synchronous reporting: %v", err)
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	ftpReports.Store(q)
	go q.run(ctx)
	return func() {
		cancel()
		ftpReports.CompareAndSwap(q, nil)
		_ = q.db.Close()
	}
}

func openFTPOutbox(dir string, api *service.JMService) (*ftpOutbox, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(filepath.Join(dir, "ftp-operations.db"), 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(ftpBucket)
		return err
	}); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Share a durable commit between concurrent reports.
	db.MaxBatchSize = ftpBatchSize
	db.MaxBatchDelay = 100 * time.Microsecond
	q := &ftpOutbox{db: db, api: api, wake: make(chan struct{}, 1), cleanup: make(chan ftpCleanup)}
	q.confirmed.Store(newFTPConfirmation())
	return q, nil
}

func ReportFTPLog(api *service.JMService, log model.FTPLog) error {
	if q := ftpReports.Load(); q != nil {
		if err := q.put(log); err == nil {
			return nil
		} else {
			logger.Errorf("Persist FTP log %s, falling back to Core: %v", log.ID, err)
		}
	}
	_, err := api.CreateFileOperationLogs([]model.FTPLog{log})
	return err
}

func (q *ftpOutbox) put(log model.FTPLog) error {
	data, err := json.Marshal(log)
	if err != nil {
		return err
	}
	var cleanup ftpCleanup
	select {
	case cleanup = <-q.cleanup:
	default:
	}
	err = q.db.Batch(func(tx *bolt.Tx) error {
		if err := cleanup.apply(tx); err != nil {
			return err
		}
		return tx.Bucket(ftpBucket).Put([]byte(log.ID), data)
	})
	if cleanup.done != nil {
		cleanup.done <- err
	}
	if err == nil {
		select {
		case q.wake <- struct{}{}:
		default:
		}
	}
	return err
}

// FTPLogPending prevents the payload and has_file update from overtaking the log.
func FTPLogPending(id string) bool {
	q := ftpReports.Load()
	return q != nil && q.pending(id)
}

func (q *ftpOutbox) pending(id string) bool {
	var pending bool
	err := q.db.View(func(tx *bolt.Tx) error {
		pending = tx.Bucket(ftpBucket).Get([]byte(id)) != nil
		return nil
	})
	return err != nil || pending
}

// WaitFTPLog waits only for the caller's log. A timeout leaves the file on
// disk for recovery if Core is unavailable.
func WaitFTPLog(id string, timeout time.Duration) bool {
	q := ftpReports.Load()
	if q == nil {
		return true
	}
	var deadline <-chan time.Time
	for {
		// Subscribe before checking the database so a commit cannot be missed.
		batch := q.confirmed.Load()
		if slices.Contains(batch.ids, id) || !q.pending(id) {
			return true
		}
		if deadline == nil {
			deadline = time.After(timeout)
		}
		select {
		case batch.urgent <- struct{}{}:
		default:
		}
		select {
		case <-batch.next:
		case <-deadline:
			return false
		}
	}
}

func (q *ftpOutbox) run(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	delay := time.Second
	var urgent <-chan struct{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-urgent:
		}
		urgent = nil
		more, err := q.flush()
		if err != nil {
			logger.Errorf("Send FTP operation logs, retry in %s: %v", delay, err)
			timer.Reset(delay)
			delay = min(30*time.Second, 2*delay)
			continue
		}
		delay = time.Second
		if more {
			timer.Reset(0)
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-q.wake:
			// A waiting file can skip batching, never the retry backoff.
			urgent = q.confirmed.Load().urgent
			timer.Reset(5 * time.Millisecond)
		}
	}
}

func (q *ftpOutbox) flush() (bool, error) {
	var logs []model.FTPLog
	err := q.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(ftpBucket).Cursor()
		k, v := c.Seek([]byte(q.after))
		if q.after != "" && string(k) == q.after {
			k, v = c.Next()
		}
		if k == nil {
			k, v = c.First()
		}
		for ; k != nil && len(logs) < ftpBatchSize; k, v = c.Next() {
			var log model.FTPLog
			if err := json.Unmarshal(v, &log); err != nil {
				return err
			}
			logs = append(logs, log)
		}
		return nil
	})
	if err != nil || len(logs) == 0 {
		return false, err
	}
	// Move past a rejected row on the next pass so other sessions can progress.
	q.after = logs[len(logs)-1].ID
	confirmed, sendErr := q.send(logs)
	if len(confirmed) == 0 {
		return false, sendErr
	}
	// Publish successes (including partial batches) before local cleanup.
	batch := newFTPConfirmation()
	batch.ids = make([]string, len(confirmed))
	for i, log := range confirmed {
		batch.ids[i] = log.ID
	}
	close(q.confirmed.Swap(batch).next)

	if sendErr == nil {
		q.after = ""
	}
	// In a stream of small files let the next insert delete the confirmed
	// rows in the same transaction. Drain idle queues independently.
	cleanup := ftpCleanup{ids: batch.ids}
	if len(logs) < ftpBatchSize {
		cleanup.done = make(chan error, 1)
		select {
		case q.cleanup <- cleanup:
			return true, errors.Join(sendErr, <-cleanup.done)
		case <-time.After(8 * time.Millisecond):
		}
	}
	var more bool
	err = q.db.Update(func(tx *bolt.Tx) error {
		if err := cleanup.apply(tx); err != nil {
			return err
		}
		k, _ := tx.Bucket(ftpBucket).Cursor().First()
		more = k != nil
		return nil
	})
	return more, errors.Join(sendErr, err)
}

func (q *ftpOutbox) send(logs []model.FTPLog) ([]model.FTPLog, error) {
	status, err := q.api.CreateFileOperationLogs(logs)
	if err == nil {
		return logs, nil
	}
	if status != http.StatusBadRequest || len(logs) == 1 {
		return nil, err
	}
	// Isolate invalid rows without blocking the rest of the batch.
	mid := len(logs) / 2
	left, e1 := q.send(logs[:mid])
	right, e2 := q.send(logs[mid:])
	return append(left, right...), errors.Join(e1, e2)
}
