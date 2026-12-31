package proxy

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/proxy/recorderstorage"
	"github.com/jumpserver/koko/pkg/session"
	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

// Lion also writes to ftp_files. Only closed, atomically published KoKo files
// are eligible for live recovery.
const ftpPendingDir = ".pending"

type ftpUploadQueue struct {
	jobs   chan func()
	rescan chan struct{}
	active sync.Map
}

var ftpUploads = sync.OnceValue(func() *ftpUploadQueue {
	q := &ftpUploadQueue{jobs: make(chan func(), 64), rescan: make(chan struct{}, 1)}
	for range 4 {
		go func() {
			for job := range q.jobs {
				job()
			}
		}()
	}
	return q
})

func (q *ftpUploadQueue) newJob(r *FTPFileRecorder, id, path, target string) func() {
	if _, exists := q.active.LoadOrStore(id, struct{}{}); exists {
		return nil
	}
	return func() {
		defer q.active.Delete(id)
		r.uploadFile(id, path, target)
	}
}

// SFTP requests never wait for queue capacity.
func (q *ftpUploadQueue) tryEnqueue(r *FTPFileRecorder, id, path, target string) {
	job := q.newJob(r, id, path, target)
	if job == nil {
		return
	}
	select {
	case q.jobs <- job:
	default:
		q.active.Delete(id)
		select {
		case q.rescan <- struct{}{}:
		default:
		}
	}
}

func (r *FTPFileRecorder) QueueUpload(id, path, target string) {
	ftpUploads().tryEnqueue(r, id, path, target)
}

// MigrateLegacyFTPFile moves a closed pre-start file into the same durable
// retry path as new recordings, even when Core is currently unreachable.
func MigrateLegacyFTPFile(root, path string) error {
	id, day := filepath.Base(path), filepath.Base(filepath.Dir(path))
	if _, err := time.Parse(time.DateOnly, day); err != nil || filepath.Dir(path) != filepath.Join(root, day) {
		return nil
	}
	dir := filepath.Join(root, ftpPendingDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return os.Rename(path, filepath.Join(dir, id+"."+day))
}

func RecoverFTPFiles(ctx context.Context, api *service.JMService, started time.Time) {
	q := ftpUploads()
	cfg := config.GetConf()
	dir := filepath.Join(cfg.FTPFileFolderPath, ftpPendingDir)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := q.recover(ctx, api, dir, started, cfg.UploadFailedFTPFile); err != nil {
			logger.Errorf("Scan pending FTP files: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-q.rescan:
		}
	}
}

func (q *ftpUploadQueue) recover(ctx context.Context, api *service.JMService, dir string, started time.Time, recoverOld bool) error {
	fd, err := os.Open(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer fd.Close()
	loadStorage := sync.OnceValue(func() *FTPFileRecorder { return GetFTPFileRecorder(api) })
	notifyOnly := &FTPFileRecorder{jmsService: api}
	for ctx.Err() == nil {
		entries, err := fd.ReadDir(64)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if len(entries) == 0 {
			break
		}
		for _, entry := range entries {
			id, day, ok := strings.Cut(strings.TrimSuffix(entry.Name(), ".sent"), ".")
			if !ok || !common.IsUUID(id) || !entry.Type().IsRegular() {
				continue
			}
			if _, err := time.Parse(time.DateOnly, day); err != nil {
				continue
			}
			if _, active := q.active.Load(id); active || session.FTPLogPending(id) {
				continue
			}
			if !recoverOld {
				info, err := entry.Info()
				if err != nil || info.ModTime().Before(started) {
					continue
				}
			}
			recorder := notifyOnly
			if !strings.HasSuffix(entry.Name(), ".sent") {
				recorder = loadStorage()
				if !recorder.Enabled() {
					continue
				}
			}
			job := q.newJob(recorder, id, filepath.Join(dir, entry.Name()), model.FtpTargetPrefix+"/"+day+"/"+id)
			if job == nil {
				continue
			}
			select {
			case q.jobs <- job:
			case <-ctx.Done():
				q.active.Delete(id)
				return nil
			}
		}
	}
	return nil
}

func retryFTP(send func() error) error {
	var err error
	for attempt := range 4 {
		if attempt > 0 {
			delay := (250 * time.Millisecond) << (attempt - 1)
			time.Sleep(delay + rand.N(delay/2))
		}
		if err = send(); err == nil {
			break
		}
	}
	return err
}

func (r *FTPFileRecorder) uploadFile(id, path, target string) {
	if !session.WaitFTPLog(id, 1500*time.Millisecond) {
		return
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return
	}
	if !strings.HasSuffix(path, ".sent") {
		storage := r.storage
		upload := func() error { return storage.Upload(path, target) }
		err := retryFTP(upload)
		if err != nil && storage.TypeName() != "server" {
			logger.Errorf("Upload FTP file %s to %s, falling back to Core: %v", id, storage.TypeName(), err)
			storage = recorderstorage.FTPServerStorage{StorageType: "server", JmsService: r.jmsService}
			err = retryFTP(upload)
		}
		if err != nil {
			logger.Errorf("Upload FTP file %s: %v", id, err)
			return
		}
		if storage.TypeName() == "server" {
			// Core confirms has_file in the upload response, including fallback uploads.
			removeUploadedFTPFile(id, path)
			return
		}
		// Direct storage still needs a separate, retryable notification.
		if err := os.Rename(path, path+".sent"); err == nil {
			path += ".sent"
		} else {
			logger.Errorf("Checkpoint FTP upload %s: %v", id, err)
		}
	}
	if err := retryFTP(func() error { return r.jmsService.FinishFTPFile(id) }); err != nil {
		logger.Errorf("Notify FTP file %s upload failed: %v", id, err)
		return
	}
	removeUploadedFTPFile(id, path)
}

func removeUploadedFTPFile(id, path string) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		logger.Errorf("Remove uploaded FTP file %s: %v", id, err)
	}
}
