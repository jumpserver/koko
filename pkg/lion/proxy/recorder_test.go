package proxy

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

type stubLionFTPStorage struct {
	typeName string
	failIDs  map[string]bool
	uploads  atomic.Int32
}

func (s *stubLionFTPStorage) TypeName() string { return s.typeName }

func (s *stubLionFTPStorage) Upload(_, target string) error {
	s.uploads.Add(1)
	for id, shouldFail := range s.failIDs {
		if shouldFail && strings.HasSuffix(target, "/"+id) {
			return errors.New("primary upload failed")
		}
	}
	return nil
}

type blockingLionFTPStorage struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingLionFTPStorage) TypeName() string { return "s3" }

func (b *blockingLionFTPStorage) Upload(_, _ string) error {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return errors.New("simulated lion upload failure")
}

func TestLionFTPFileRecorderUsesLionPathAndFallbackPreservesPrimary(t *testing.T) {
	lionDir := t.TempDir()
	kokoDir := t.TempDir()
	cfg := config.GetConf()
	cfg.FTPFilePath = lionDir
	cfg.FTPFileFolderPath = kokoDir
	previous := config.GlobalConfig
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = previous })

	var coreUploads, finishCalls atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			coreUploads.Add(1)
		case http.MethodPatch:
			finishCalls.Add(1)
		default:
			t.Errorf("unexpected method %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer core.Close()

	api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}

	primary := &stubLionFTPStorage{typeName: "s3", failIDs: map[string]bool{"lion-fallback": true}}
	recorder := NewFTPFileRecord(api, primary, 1024*1024)
	if recorder.TargetPrefix != FTPTargetPrefix || recorder.MaxStoreFileSize != 1024*1024 {
		t.Fatalf("unexpected recorder metadata: prefix=%q max=%d", recorder.TargetPrefix, recorder.MaxStoreFileSize)
	}

	now := common.NewUTCTime(time.Now())
	if err := recorder.RecordWrite(&model.FTPLog{ID: "lion-fallback", DateStart: now}, []byte("payload")); err != nil {
		t.Fatalf("RecordWrite: %v", err)
	}
	expectedPath := filepath.Join(lionDir, now.UTC().Format("2006-01-02"), "lion-fallback")
	if _, err := os.Stat(expectedPath); err != nil {
		t.Fatalf("expected Lion recorder to write under FTPFilePath %s: %v", expectedPath, err)
	}

	recorder.UploadFile(0, "lion-fallback")
	if coreUploads.Load() != 1 || finishCalls.Load() != 1 {
		t.Fatalf("expected 1 core fallback upload and 1 finish call, got uploads=%d finish=%d", coreUploads.Load(), finishCalls.Load())
	}

	beforePrimary := primary.uploads.Load()
	beforeCore := coreUploads.Load()
	if err := recorder.RecordWrite(&model.FTPLog{ID: "lion-primary", DateStart: now}, []byte("ok")); err != nil {
		t.Fatalf("RecordWrite primary: %v", err)
	}
	recorder.UploadFile(0, "lion-primary")
	if primary.uploads.Load() != beforePrimary+1 || coreUploads.Load() != beforeCore {
		t.Fatalf("fallback mutated primary storage: primary=%d core=%d", primary.uploads.Load()-beforePrimary, coreUploads.Load()-beforeCore)
	}
}

func withTempLionFTPPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cfg := config.GetConf()
	cfg.FTPFilePath = dir
	previous := config.GlobalConfig
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = previous })
	return dir
}

func dirHasFiles(dir string) bool {
	found := false
	_ = filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			found = true
		}
		return nil
	})
	return found
}

func TestLionFTPFileRecorderRemoveFtpLogCleansUpInFlightUpload(t *testing.T) {
	lionDir := withTempLionFTPPath(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() {
		releaseOnce.Do(func() { close(release) })
	}
	t.Cleanup(unblock)

	recorder := NewFTPFileRecord(nil, &blockingLionFTPStorage{started: started, release: release}, 1024*1024)
	ftpLog := &model.FTPLog{ID: "lion-inflight", DateStart: common.NewUTCTime(time.Now())}
	if err := recorder.RecordWrite(ftpLog, []byte("partial")); err != nil {
		t.Fatal(err)
	}
	recorder.FinishFTPFile(ftpLog.ID)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upload did not start")
	}
	recorder.RemoveFtpLog(ftpLog.ID)
	unblock()

	expectedPath := filepath.Join(lionDir, ftpLog.DateStart.UTC().Format("2006-01-02"), ftpLog.ID)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(expectedPath); os.IsNotExist(err) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected removed local file %s to be deleted", expectedPath)
}

func TestLionFTPFileRecorderConcurrentLifecycleLeavesNoLeftoverFiles(t *testing.T) {
	subDir := withTempLionFTPPath(t)
	recorder := NewFTPFileRecord(nil, &stubLionFTPStorage{typeName: "s3"}, 1024*1024)
	ftpLog := &model.FTPLog{ID: "lion-concurrent", DateStart: common.NewUTCTime(time.Now())}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = recorder.RecordWrite(ftpLog, []byte("chunk"))
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recorder.FinishFTPFile(ftpLog.ID)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		recorder.RemoveFtpLog(ftpLog.ID)
	}()
	wg.Wait()
	recorder.FinishFTPFile(ftpLog.ID)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !dirHasFiles(subDir) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected no orphaned local FTP files after concurrent lifecycle")
}
