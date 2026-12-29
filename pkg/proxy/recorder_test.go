package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/proxy/recorderstorage"
	"github.com/jumpserver/koko/pkg/session"
	sdkcommon "github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/koko/sdk-go/storage"
)

func TestCommandRecorderReportsSessionTotal(t *testing.T) {
	updates := make(chan map[string]any, 3)
	var failClose atomic.Bool
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data map[string]any
		if r.Method != http.MethodPatch || json.NewDecoder(r.Body).Decode(&data) != nil {
			t.Error("invalid session update")
		}
		if failClose.Swap(false) {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": path.Base(r.URL.Path), "is_finished": true, "has_command": data["command_amount"] != float64(0),
			})
		}
		updates <- data
	}))
	defer core.Close()
	api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	record := func(count *CommandCount, store storage.CommandStorage) {
		recorder := count.NewRecorder(store, false)
		recorder.Record(&model.Command{SessionID: count.sessionID})
		recorder.End()
		recorder.Wait()
	}
	saved := winRMTestCommandStorage{make(chan []*model.Command, 3)}
	for _, want := range []int{0, 2} {
		count := NewCommandCount(api, common.UUID())
		record(count, storage.NewNullStorage())
		for range want {
			record(count, saved)
		}
		if err := count.Finish(); err != nil {
			t.Fatal(err)
		}
		if data := <-updates; data["command_amount"] != float64(want) || data["is_finished"] != true {
			t.Fatalf("expected %d commands on close, got %v", want, data)
		}
		if want > 0 {
			record(count, saved)
			if data := <-updates; data["command_amount"] != float64(want+1) || len(data) != 1 {
				t.Fatalf("late command must update only the total: %v", data)
			}
		}
	}

	count := NewCommandCount(api, common.UUID())
	recorder := count.NewRecorder(winRMTestCommandStorage{make(chan []*model.Command, 1)}, false)
	recorder.Record(&model.Command{SessionID: count.sessionID})
	failClose.Store(true)
	if count.Finish() == nil {
		t.Fatal("expected failed close")
	}
	recorder.End()
	recorder.Wait()
	session.RetryCommandReports(api)
	if len(updates) != 2 {
		t.Fatalf("expected one retry with the final total, got %d requests", len(updates))
	}
	for _, want := range []float64{0, 1} {
		if data := <-updates; data["is_finished"] != true || data["command_amount"] != want {
			t.Fatalf("expected %v commands on close, got %v", want, data)
		}
	}
}

type retryCommandStorage struct{ batches [][]*model.Command }

func (*retryCommandStorage) TypeName() string { return "server" }
func (s *retryCommandStorage) BulkSave(commands []*model.Command) error {
	s.batches = append(s.batches, commands)
	if len(s.batches) <= 8 {
		return errors.New("batch rejected")
	}
	return nil
}

func TestCommandRecorderDropsOldestOnRepeatedFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &retryCommandStorage{}
		recorder := NewCommandCount(nil, "").NewRecorder(store, false)
		for _, input := range []string{"first", "second", "third"} {
			recorder.Record(&model.Command{Input: input})
		}
		start := time.Now()
		recorder.End()
		<-recorder.done
		if len(store.batches) != 9 || recorder.Amount() != 1 {
			t.Fatalf("attempts=%d stored=%d", len(store.batches), recorder.Amount())
		}
		if len(store.batches[6]) != 3 || len(store.batches[7]) != 2 || store.batches[7][0].Input != "second" ||
			store.batches[8][0].Input != "third" {
			t.Fatal("expected one eviction per failure starting with the seventh")
		}
		if elapsed := time.Since(start); elapsed != 7900*time.Millisecond {
			t.Fatalf("unexpected close backoff: %v", elapsed)
		}
	})
}

func TestCommandRecorderGatewayFailure(t *testing.T) {
	cfg := config.GetConf()
	cfg.DataFolderPath = t.TempDir()
	previous := config.GlobalConfig
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = previous })

	var attempts atomic.Int32
	var firstID atomic.Value
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path != service.SessionCommandURL {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var events []storage.CommandEvent
		if json.NewDecoder(r.Body).Decode(&events) != nil || len(events) != 1 || events[0].ID == "" {
			t.Error("missing event ID")
			return
		}
		id := events[0].ID
		if attempts.Add(1) == 1 {
			firstID.Store(id)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if firstID.Load() != id {
			t.Error("retry changed the execution ID")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"audit_protocol":1,"routing":"component","event_ids":["` + id + `"],"disposition":"stored","storage":{"type":"server"}}`))
	}))
	defer core.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	count := NewCommandCount(client, common.UUID())
	cmd := &model.Command{SessionID: count.sessionID, Input: "whoami"}
	count.RecordOne(storage.NewCommandStorage(client, &model.TerminalConfig{}), cmd)
	if attempts.Load() != 2 || count.Amount() != 1 {
		t.Fatal("expected the retried command to be counted once")
	}
	count.RecordOne(storage.ESCommandStorage{Hosts: []string{core.URL}, Index: "commands"}, cmd)
	if attempts.Load() != 2 || count.Amount() != 1 {
		t.Fatal("ambiguous ES write was counted or sent to Core")
	}
	if files, err := os.ReadDir(cfg.DataFolderPath); err != nil || len(files) != 0 {
		t.Fatalf("unexpected local upload data: %v, %v", files, err)
	}
}

func TestCommandRecorderDatabaseReceiptRetry(t *testing.T) {
	batches := make(chan []storage.CommandEvent, 12)
	alerts := make(chan []model.Command, 12)
	stored := make(chan struct{})
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case service.NotificationCommandURL:
			var commands []model.Command
			if err := json.NewDecoder(r.Body).Decode(&commands); err != nil {
				t.Error(err)
			}
			alerts <- commands
			if len(alerts) == 1 {
				// Hold the first failure until the audit upload is confirmed.
				select {
				case <-stored:
				case <-time.After(5 * time.Second):
					t.Error("alert delivery blocked command storage")
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case service.SessionCommandURL:
			var events []storage.CommandEvent
			if err := json.NewDecoder(r.Body).Decode(&events); err != nil {
				t.Error(err)
			}
			batches <- events
			if r.Header.Get("X-JMS-Audit-Protocol") != "1" {
				t.Error("missing audit protocol")
			}
			var ids []string
			for _, event := range events {
				ids = append(ids, event.ID)
			}
			if len(batches) == 1 && len(ids) > 0 {
				ids[0] = common.UUID()
			} else if len(batches) == 2 {
				close(stored)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"audit_protocol": 1, "routing": "component", "event_ids": ids,
				"disposition": "stored", "storage": map[string]string{"type": "server"},
			})
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer core.Close()
	api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	recorder := CommandRecorder{CommandCount: NewCommandCount(api, ""), nativeDatabase: true, storage: storage.ServerStorage{StorageType: "server"},
		queue: make(chan *model.Command, 3), closed: make(chan struct{}), done: make(chan struct{})}
	local := &model.Command{SessionID: common.UUID(), Input: "SELECT 1", RiskLevel: model.RejectLevel}
	acl := &model.Command{SessionID: local.SessionID, Input: "SELECT 2", RiskLevel: model.WarningLevel,
		CmdFilterAclId: common.UUID(), CmdGroupId: common.UUID()}
	recorder.Record(local)
	recorder.Record(local)
	recorder.Record(acl)
	recorder.End()
	recorder.record()

	if amount := recorder.Amount(); amount != 3 {
		t.Fatalf("stored command count after retry = %d", amount)
	}
	if len(alerts) != 2 {
		t.Fatalf("got %d alert batches", len(alerts))
	}
	<-alerts
	if commands := <-alerts; len(commands) != 1 || commands[0].CmdFilterAclId != acl.CmdFilterAclId {
		t.Fatalf("expected only the ACL warning, got %+v", commands)
	}
	if len(batches) != 2 {
		t.Fatalf("got %d command uploads", len(batches))
	}
	first, retry := <-batches, <-batches
	if len(first) != 3 || len(retry) != 3 || first[0].ID == first[1].ID || retry[2].CmdGroupId != acl.CmdGroupId {
		t.Fatal("retry lost distinct executions or rule metadata")
	}
	for i, event := range first {
		if !common.ValidUUIDString(event.ID) || event.ID != retry[i].ID {
			t.Fatal("event ID changed after an unconfirmed write")
		}
	}
}

func TestTerminalCastKeepsOriginalRows(t *testing.T) {
	cfg := config.GetConf()
	cfg.DataFolderPath = t.TempDir()
	cfg.ReplayFolderPath = filepath.Join(cfg.DataFolderPath, "replays")
	previous := config.GlobalConfig
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = previous })

	start := time.Now()
	sessionStart := sdkcommon.NewUTCTime(start.AddDate(0, 0, -1))
	info := &ReplyInfo{TimeStamp: start, Width: 80, Height: 24, Session: &model.Session{DateStart: sessionStart}}
	const id = "01234567-89ab-4cde-8fab-0123456789ab"
	r, err := NewReplayRecord(id, nil, recorderstorage.ServerStorage{StorageType: "server"}, info)
	if err != nil {
		t.Fatal(err)
	}
	defer r.file.Close()
	path := filepath.Join(cfg.DataFolderPath, "session_recordings", sessionStart.Format(time.DateOnly), id, id+".cast")
	if stat, err := os.Stat(path); err != nil || stat.Size() != 0 {
		t.Fatalf("expected an empty file before the first terminal output: %v", err)
	}
	output := bytes.Repeat([]byte("x"), 70<<10)
	r.Record(output)
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Count(raw, []byte{'\n'}) != 2 || !bytes.Contains(raw, output) || r.Writer.Timestamp != start {
		t.Fatalf("expected one header and one complete event on the recorder's original clock: %v", err)
	}
}

type stubProxyFTPStorage struct {
	typeName string
	failIDs  map[string]bool
	uploads  atomic.Int32
}

func (s *stubProxyFTPStorage) TypeName() string { return s.typeName }

func (s *stubProxyFTPStorage) Upload(_, target string) error {
	s.uploads.Add(1)
	for id, shouldFail := range s.failIDs {
		if shouldFail && strings.HasSuffix(target, "/"+id) {
			return errors.New("primary upload failed")
		}
	}
	return nil
}

func TestFTPFileRecorderFallbackDoesNotMutateStorageAndIsRaceFree(t *testing.T) {
	cfg := config.GetConf()
	cfg.FTPFileFolderPath = t.TempDir()
	previous := config.GlobalConfig
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = previous })

	var coreUploads, finishCalls atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			coreUploads.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case http.MethodPatch:
			finishCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected method %s %s", r.Method, r.URL.Path)
		}
	}))
	defer core.Close()

	api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}

	failIDs := map[string]bool{}
	const workers = 6
	ids := make([]string, workers)
	for i := range workers {
		ids[i] = "fail-" + string(rune('a'+i))
		failIDs[ids[i]] = true
	}
	primary := &stubProxyFTPStorage{typeName: "s3", failIDs: failIDs}
	recorder := NewFTPFileRecord(api, primary, 1024*1024)

	createFile := func(id string) {
		t.Helper()
		info, createErr := recorder.CreateFTPFileInfo(&model.FTPLog{
			ID:        id,
			DateStart: sdkcommon.NewUTCTime(time.Now()),
		})
		if createErr != nil {
			t.Fatalf("CreateFTPFileInfo(%s): %v", id, createErr)
		}
		if err := info.WriteFromReader(strings.NewReader("payload-" + id)); err != nil {
			t.Fatalf("WriteFromReader(%s): %v", id, err)
		}
		_ = info.Close()
	}

	for _, id := range ids {
		createFile(id)
	}

	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(logID string) {
			defer wg.Done()
			recorder.UploadFile(0, logID)
		}(id)
	}
	wg.Wait()

	if recorder.storage != primary {
		t.Fatalf("fallback mutated shared recorder.storage to %T", recorder.storage)
	}
	if coreUploads.Load() != workers {
		t.Fatalf("expected %d fallback uploads to Core, got %d", workers, coreUploads.Load())
	}
	if finishCalls.Load() != workers {
		t.Fatalf("expected %d FinishFTPFile calls, got %d", workers, finishCalls.Load())
	}
	for _, id := range ids {
		if recorder.getFTPFile(id) != nil {
			t.Fatalf("expected ftpLogMap entry %s to be removed after upload", id)
		}
	}

	// Subsequent upload must still use primary storage rather than Core fallback.
	createFile("ok-after-fallback")
	beforeCore := coreUploads.Load()
	beforePrimary := primary.uploads.Load()
	recorder.UploadFile(0, "ok-after-fallback")
	if primary.uploads.Load() != beforePrimary+1 {
		t.Fatalf("expected subsequent upload to use primary storage, uploads=%d", primary.uploads.Load()-beforePrimary)
	}
	if coreUploads.Load() != beforeCore {
		t.Fatalf("subsequent upload unexpectedly fell back to Core")
	}
}

func TestFTPFileRecorderNilStorageIsSafe(t *testing.T) {
	recorder := NewFTPFileRecord(nil, nil, 1024)
	if !recorder.isNullStorage() {
		t.Fatal("expected nil storage to be treated as null storage")
	}
	recorder.UploadFile(0, "missing")

	negRecorder := NewFTPFileRecord(nil, &stubProxyFTPStorage{typeName: "s3"}, -1)
	if !negRecorder.isNullStorage() {
		t.Fatal("expected negative MaxFileSize to be treated as null storage")
	}
}

func withTempFTPFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cfg := config.GetConf()
	cfg.FTPFileFolderPath = dir
	previous := config.GlobalConfig
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = previous })
	return dir
}

func waitForFTPMapRemoval(t *testing.T, recorder *FTPFileRecorder, id string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if recorder.getFTPFile(id) == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected ftpLogMap entry %q to be cleared", id)
}

func TestFTPFileRecorderNilServiceUploadAndFallback(t *testing.T) {
	withTempFTPFolder(t)
	primary := &stubProxyFTPStorage{typeName: "s3", failIDs: map[string]bool{"nil-fail": true}}
	recorder := NewFTPFileRecord(nil, primary, 1024*1024)

	for _, tc := range []struct {
		id            string
		expectRemoved bool
	}{
		{id: "nil-ok", expectRemoved: true},
		{id: "nil-fail", expectRemoved: false},
	} {
		info, err := recorder.CreateFTPFileInfo(&model.FTPLog{
			ID:        tc.id,
			DateStart: sdkcommon.NewUTCTime(time.Now()),
		})
		if err != nil {
			t.Fatal(err)
		}
		absPath := info.absFilePath
		_ = info.WriteFromReader(strings.NewReader("payload"))
		_ = info.Close()
		recorder.UploadFile(0, tc.id)
		_, statErr := os.Stat(absPath)
		if tc.expectRemoved && !os.IsNotExist(statErr) {
			t.Fatalf("expected uploaded local file to be removed, stat err=%v", statErr)
		}
		if !tc.expectRemoved && statErr != nil {
			t.Fatalf("expected failed upload local file to be retained for recovery, stat err=%v", statErr)
		}
	}
}

func TestFTPFileRecorderRejectsInvalidIDs(t *testing.T) {
	withTempFTPFolder(t)
	recorder := NewFTPFileRecord(nil, &stubProxyFTPStorage{typeName: "s3"}, 1024)
	for _, badID := range []string{"", ".", "..", "../escape", "sub/id", "..\\escape", "bad\x00id"} {
		ftpLog := &model.FTPLog{
			ID:        badID,
			DateStart: sdkcommon.NewUTCTime(time.Now()),
		}
		if _, err := recorder.CreateFTPFileInfo(ftpLog); err == nil {
			t.Fatalf("expected error for invalid FTP file ID %q", badID)
		}
		// Even an oversized chunk must reject invalid IDs instead of inserting into ftpLogMap.
		if err := recorder.ChunkedRecord(ftpLog, bytes.NewReader(nil), 0, 2048); err == nil {
			t.Fatalf("expected ChunkedRecord error for invalid FTP file ID %q", badID)
		}
		if recorder.getFTPFile(badID) != nil {
			t.Fatalf("invalid FTP file ID %q was inserted into ftpLogMap", badID)
		}
	}
}

func TestFTPFileRecorderRecordErrorDiscardsWithoutUploading(t *testing.T) {
	withTempFTPFolder(t)
	primary := &stubProxyFTPStorage{typeName: "s3"}
	recorder := NewFTPFileRecord(nil, primary, 1024*1024)
	ftpLog := &model.FTPLog{
		ID:        "reader-err-id",
		DateStart: sdkcommon.NewUTCTime(time.Now()),
	}
	if err := recorder.Record(ftpLog, failingReader{err: errors.New("broken stream")}); err == nil {
		t.Fatal("expected Record to return reader error")
	}
	if primary.uploads.Load() != 0 {
		t.Fatalf("expected zero uploads on reader error, got %d", primary.uploads.Load())
	}
	if recorder.getFTPFile(ftpLog.ID) != nil {
		t.Fatal("expected ftpLogMap entry to be removed on reader error")
	}
}

func TestFTPFileRecorderDiscardDuringInFlightFailingUploadRemovesFile(t *testing.T) {
	withTempFTPFolder(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() {
		releaseOnce.Do(func() { close(release) })
	}
	t.Cleanup(unblock)

	var coreUploads atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		coreUploads.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer core.Close()
	api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}

	blockingStore := &blockingFailingProxyFTPStorage{started: started, release: release}
	recorder := NewFTPFileRecord(api, blockingStore, 1024*1024)
	ftpLog := &model.FTPLog{
		ID:        "finish-then-discard",
		DateStart: sdkcommon.NewUTCTime(time.Now()),
	}
	info, err := recorder.CreateFTPFileInfo(ftpLog)
	if err != nil {
		t.Fatal(err)
	}
	absPath := info.absFilePath
	_ = info.WriteFromReader(strings.NewReader("partial-data"))

	recorder.FinishFTPFile(ftpLog.ID)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upload did not start")
	}
	recorder.DiscardFTPFile(ftpLog.ID)
	unblock()

	waitForFTPMapRemoval(t, recorder, ftpLog.ID)
	if _, err := os.Stat(absPath); !os.IsNotExist(err) {
		t.Fatalf("expected discarded local file to be removed, stat err=%v", err)
	}
	if blockingStore.attempts.Load() != 1 {
		t.Fatalf("expected discard to stop further primary retries, got %d attempts", blockingStore.attempts.Load())
	}
	if coreUploads.Load() != 0 {
		t.Fatalf("expected discard to prevent Core fallback upload, got %d uploads", coreUploads.Load())
	}
}

type failingReader struct {
	err error
}

func (f failingReader) Read(_ []byte) (int, error) {
	return 0, f.err
}

type blockingFailingProxyFTPStorage struct {
	started  chan struct{}
	release  chan struct{}
	once     sync.Once
	attempts atomic.Int32
}

func (b *blockingFailingProxyFTPStorage) TypeName() string { return "s3" }

func (b *blockingFailingProxyFTPStorage) Upload(_, _ string) error {
	b.attempts.Add(1)
	b.once.Do(func() { close(b.started) })
	<-b.release
	return errors.New("simulated upload failure")
}

func TestFTPFileRecorderSameIDConcurrentLifecycleIsRaceFree(t *testing.T) {
	cfg := config.GetConf()
	cfg.FTPFileFolderPath = t.TempDir()
	previous := config.GlobalConfig
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = previous })

	primary := &stubProxyFTPStorage{typeName: "s3"}
	recorder := NewFTPFileRecord(nil, primary, 1024*1024)
	ftpLog := &model.FTPLog{
		ID:        "same-id-race",
		DateStart: sdkcommon.NewUTCTime(time.Now()),
	}

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			payload := strings.NewReader("chunk-data")
			_ = recorder.ChunkedRecord(ftpLog, payload, int64(n*10), int64(payload.Len()))
		}(i)
	}
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recorder.FinishFTPFile(ftpLog.ID)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		recorder.DiscardFTPFile(ftpLog.ID)
	}()
	wg.Wait()
	// Finalize any chunk goroutine that created a fresh entry after the earlier Finish/Discard calls.
	recorder.FinishFTPFile(ftpLog.ID)

	// Allow any spawned FinishFTPFile upload goroutine to finish before TempDir cleanup.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if recorder.getFTPFile(ftpLog.ID) == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if recorder.getFTPFile(ftpLog.ID) != nil {
		t.Fatal("expected ftpLogMap entry to be cleared")
	}
	var leftover []string
	_ = filepath.Walk(cfg.FTPFileFolderPath, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			leftover = append(leftover, p)
		}
		return nil
	})
	if len(leftover) != 0 {
		t.Fatalf("expected no orphaned local FTP files after concurrent lifecycle, got %v", leftover)
	}
}

func TestFTPFileRecorderChunkedRecordAllowsOverlappingChunksWithinLimit(t *testing.T) {
	withTempFTPFolder(t)
	primary := &stubProxyFTPStorage{typeName: "s3"}
	// Limit is 100 bytes; writing two overlapping 60-byte chunks sums to 120 bytes
	// while the actual file size on disk remains 60 bytes (< 100).
	recorder := NewFTPFileRecord(nil, primary, 100)
	ftpLog := &model.FTPLog{
		ID:        "overlap-chunk-ok",
		DateStart: sdkcommon.NewUTCTime(time.Now()),
	}
	chunk := bytes.Repeat([]byte("a"), 60)
	if err := recorder.ChunkedRecord(ftpLog, bytes.NewReader(chunk), 0, int64(len(chunk))); err != nil {
		t.Fatalf("first ChunkedRecord failed: %v", err)
	}
	if err := recorder.ChunkedRecord(ftpLog, bytes.NewReader(chunk), 0, int64(len(chunk))); err != nil {
		t.Fatalf("overlapping ChunkedRecord failed: %v", err)
	}

	recorder.UploadFile(0, ftpLog.ID)
	if primary.uploads.Load() != 1 {
		t.Fatalf("expected overlapping valid file to be uploaded once, got %d uploads", primary.uploads.Load())
	}
}

type blockingReaderAt struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingReaderAt) ReadAt(p []byte, _ int64) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return len(p), nil
}

func TestFTPFileRecorderSlowReadDiscardDoesNotBlockOtherFiles(t *testing.T) {
	withTempFTPFolder(t)
	primary := &stubProxyFTPStorage{typeName: "s3"}
	recorder := NewFTPFileRecord(nil, primary, 1024*1024)

	slowLog := &model.FTPLog{
		ID:        "slow-chunk-file",
		DateStart: sdkcommon.NewUTCTime(time.Now()),
	}
	reader := &blockingReaderAt{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	chunkDone := make(chan error, 1)
	go func() {
		chunkDone <- recorder.ChunkedRecord(slowLog, reader, 0, 16)
	}()

	select {
	case <-reader.entered:
	case <-time.After(2 * time.Second):
		close(reader.release)
		t.Fatal("ChunkedRecord did not reach slow ReadAt")
	}

	// Discarding the slow file must return immediately without blocking on ReadAt.
	discardDone := make(chan struct{})
	go func() {
		defer close(discardDone)
		recorder.DiscardFTPFile(slowLog.ID)
	}()
	select {
	case <-discardDone:
	case <-time.After(1 * time.Second):
		close(reader.release)
		t.Fatal("DiscardFTPFile blocked on slow ChunkedRecord ReadAt")
	}

	// Concurrent operations on other files must not be stalled.
	otherLog := &model.FTPLog{
		ID:        "other-fast-file",
		DateStart: sdkcommon.NewUTCTime(time.Now()),
	}
	if err := recorder.Record(otherLog, strings.NewReader("fast-payload")); err != nil {
		close(reader.release)
		t.Fatalf("Record(otherLog) failed while slow file was in flight: %v", err)
	}
	waitForFTPMapRemoval(t, recorder, otherLog.ID)

	close(reader.release)
	select {
	case err := <-chunkDone:
		if err != nil {
			t.Fatalf("slow ChunkedRecord returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow ChunkedRecord did not exit after release")
	}
}
