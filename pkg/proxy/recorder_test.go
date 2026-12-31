package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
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
	r, err := NewReplayRecord(id, nil, storage.ServerStorage{StorageType: "server"}, info)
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

func TestFTPFileRecordingRanges(t *testing.T) {
	previous := config.GlobalConfig
	cfg := config.GetConf()
	cfg.FTPFileFolderPath = filepath.Join(t.TempDir(), "ftp_files")
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = previous })
	r := NewFTPFileRecord(nil, storage.FTPServerStorage{StorageType: "server"}, 9)
	f := r.Begin(8)
	defer f.Discard()
	f.RecordAt([]byte("gh"), 6)
	f.RecordAt([]byte("cd"), 2)
	f.RecordAt([]byte("de"), 3)
	// The source has changed at the offsets already seen. Only fill holes.
	f.FillGaps(bytes.NewReader([]byte("abXXXfXX")), 8)
	if got, err := os.ReadFile(f.fd.Name()); err != nil || string(got) != "abcdefgh" {
		t.Fatalf("download audit = %q, err = %v", got, err)
	}
	f.RecordAt([]byte("i"), 8)
	f.RecordAt([]byte("a"), 0)
	if f.fd != nil {
		t.Fatal("recreated an oversized recording")
	}
	f = r.Begin(-1)
	f.RecordAt([]byte("cd"), 2)
	f.Finish(&model.FTPLog{ID: "partial"}, -1)
	if entries, err := os.ReadDir(cfg.FTPFileFolderPath); err != nil || len(entries) != 0 {
		t.Fatalf("partial recording was retained: %v, %v", entries, err)
	}
}

func TestFTPServerUploadNeedsNoPatch(t *testing.T) {
	id := common.UUID()
	file := filepath.Join(t.TempDir(), id+".2026-01-01")
	if err := os.WriteFile(file, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != service.FTPLogListURL+id+"/upload/" {
			t.Error(r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"url": "/file", "has_file": requests.Add(1) > 1})
	}))
	defer core.Close()
	api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	r := NewFTPFileRecord(api, recorderstorage.FTPServerStorage{StorageType: "server", JmsService: api}, 9)
	r.uploadFile(id, file, "")
	if _, err := os.Stat(file); !os.IsNotExist(err) || requests.Load() != 2 {
		t.Fatalf("expected one retry and removal after confirmation: %v, requests=%d", err, requests.Load())
	}
}

func TestFTPQueueRecoveryWaitsUntilCancelled(t *testing.T) {
	dir, id := t.TempDir(), common.UUID()
	if err := os.WriteFile(filepath.Join(dir, id+".2026-01-01.sent"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		q := ftpUploadQueue{jobs: make(chan func())}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			if err := q.recover(ctx, nil, dir, time.Time{}, true); err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		if _, active := q.active.Load(id); !active {
			t.Fatal("recovery did not wait for queue capacity")
		}
		cancel()
		synctest.Wait()
		if _, active := q.active.Load(id); active {
			t.Fatal("cancelled upload still marked active")
		}
	})
}

func TestFTPQueueRecoversOnlyPendingNotification(t *testing.T) {
	dir, id := t.TempDir(), common.UUID()
	file := filepath.Join(dir, id+".2026-01-01.sent")
	if err := os.WriteFile(file, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPatch:
			if r.URL.Path != service.FTPLogListURL+id+"/" {
				t.Error(r.URL.Path)
			}
			_, _ = w.Write([]byte(`{"has_file":true}`))
		default:
			t.Error("re-uploaded confirmed content")
		}
	}))
	defer core.Close()
	api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	q := ftpUploadQueue{jobs: make(chan func(), 1), rescan: make(chan struct{}, 1)}
	q.jobs <- func() {}
	q.tryEnqueue(nil, id, file, "")
	if len(q.rescan) != 1 {
		t.Fatal("queue overflow did not request recovery")
	}
	<-q.jobs
	if err := q.recover(t.Context(), api, dir, time.Now(), true); err != nil || len(q.jobs) != 1 {
		t.Fatalf("missing retry: %v", err)
	}
	(<-q.jobs)()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("acknowledged file still on disk: %v", err)
	}
}
