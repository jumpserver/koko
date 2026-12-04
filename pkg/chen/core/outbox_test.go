package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver-dev/sdk-go/service"
	"github.com/jumpserver/koko/pkg/config"
)

func TestCommandRetryAfterNotificationFailure(t *testing.T) {
	var saves, notifications atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case service.TerminalConfigURL:
		case service.SessionCommandURL:
			saves.Add(1)
		case service.NotificationCommandURL:
			if notifications.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer core.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	spool, err := newOutbox(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer spool.close()
	p := &CoreProvider{client: client, spool: spool}
	for _, risk := range []int64{model.WarningLevel, model.NormalLevel} {
		if err := spool.put(envelope{Command: &model.Command{SessionID: "session", RiskLevel: risk}}); err != nil {
			t.Fatal(err)
		}
	}
	p.flush(context.Background())
	if saves.Load() != 1 {
		t.Fatalf("first flush saved %d commands", saves.Load())
	}
	p.flush(context.Background())
	files, err := filepath.Glob(filepath.Join(spool.dir, "*.json"))
	if err != nil || len(files) != 0 || saves.Load() != 2 || notifications.Load() != 2 {
		t.Fatalf("retry left %d files, %d saves, %d notifications: %v", len(files), saves.Load(), notifications.Load(), err)
	}
}

func TestRecoverReplayInSessionStartDate(t *testing.T) {
	spool, err := newOutbox(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	replays, err := newReplayStore(spool.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer spool.close()
	p := &CoreProvider{spool: spool, replays: replays}
	if err := p.recoverReplays(); err != nil {
		t.Fatal(err)
	}
	previous := config.GlobalConfig
	cfg := config.GetConf()
	cfg.ReplayMaxSize = 1
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = previous })
	g := &Grant{ID: "session", created: time.Date(2025, 1, 1, 7, 59, 0, 0, time.FixedZone("UTC+8", 8*60*60))}
	if err := replays.start(g); err != nil {
		t.Fatal(err)
	}
	if err := p.FinishReplay(g, AuditRecord{SQL: "select 1", ReplayOutput: "1", FinishedAt: g.created.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	localDir := filepath.Join(spool.dir, "session_recordings", "2024-12-31", g.ID)
	if _, err := os.Stat(filepath.Join(localDir, g.ID+".cast")); err != nil {
		t.Fatal(err)
	}
	req, err := replays.disconnect(g, true, "connect_disconnect")
	if err != nil || req == nil || req.Path != "session_recordings/2024-12-31/session" {
		t.Fatal(req, err)
	}
	if _, err := os.Stat(filepath.Join(localDir, g.ID+".0.part.cast.gz")); !os.IsNotExist(err) {
		t.Fatal("close packaged the journal before outbox delivery", err)
	}
	// Recover the closed journal before its upload request was persisted.
	for range 2 {
		if err := p.recoverReplays(); err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob(filepath.Join(spool.dir, "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("recovered %d entries: %v", len(files), err)
	}
	entry, err := readEnvelope(files[0])
	if err != nil || entry.Replay == nil || entry.Replay.replayKey != req.replayKey {
		t.Fatal(entry.Replay, err)
	}
	dir, err := p.replays.prepare(entry.Replay.replayKey)
	if err != nil {
		t.Fatal(err)
	}
	var targets []string
	_, err = uploadPreparedReplay(dir, func(_, target string) error { targets = append(targets, target); return nil })
	if err != nil || len(targets) != 2 || targets[0] != "2024-12-31/session/session.0.part.cast.gz" || targets[1] != "2024-12-31/session/session.replay.json" {
		t.Fatalf("targets %v: %v", targets, err)
	}
}

func TestLegacyReplayKeepsV3OnRetry(t *testing.T) {
	store, err := newReplayStore(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "old"
	const journal = "{\"version\":2,\"timestamp\":123}\n[1,\"o\",\"recorded\"]\n[2,"
	source := filepath.Join(store.legacyDir, id+".cast")
	if err = os.WriteFile(source, []byte(journal), 0600); err != nil {
		t.Fatal(err)
	}
	req := &replayRequest{replayKey: replayKey{SessionID: id, Path: id + ".cast.gz"}}
	archive, err := store.prepare(req.replayKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := uploadPreparedReplay(archive, func(file, target string) error {
		if file != archive || target != "1970-01-01/old.cast.gz" {
			t.Errorf("unexpected legacy upload path %s -> %s", file, target)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(before))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(gz)
	gz.Close()
	if err != nil || string(plain) != journal {
		t.Fatal("legacy journal was rewritten", err)
	}
	if err = os.Remove(source); err != nil {
		t.Fatal(err)
	} // Only the original gzip remains in the outbox.
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			f, h, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer f.Close()
			got, err := io.ReadAll(f)
			if err != nil || !bytes.Equal(got, before) || h.Filename != "old.cast.gz" || r.FormValue("version") != "3" {
				t.Errorf("unexpected legacy upload %s v%s: %v", h.Filename, r.FormValue("version"), err)
			}
			attempts++
			if attempts == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	p := CoreProvider{client: client, replays: store}
	conf := func() (model.TerminalConfig, error) { return model.TerminalConfig{}, nil }
	if err = p.uploadReplay(req, conf); err == nil || req.Uploaded {
		t.Fatal("failed upload was marked complete")
	}
	if err = p.uploadReplay(req, conf); err != nil || attempts != 2 || !req.Confirmed || req.Size != int64(len(before)) {
		t.Fatal(req, err, attempts)
	}
	if _, err = os.Stat(filepath.Join(store.legacyDir, id)); !os.IsNotExist(err) {
		t.Fatal("unexpected V5 directory", err)
	}
}

func TestRecoveryKeepsReplayLocationsSeparate(t *testing.T) {
	spool, err := newOutbox(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer spool.close()
	store, err := newReplayStore(spool.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	p := CoreProvider{spool: spool, replays: store}
	if err = p.recoverReplays(); err != nil {
		t.Fatal(err)
	}

	// An undated V5 replay already has an old-style pending request.
	const id = "session"
	if err = spool.put(envelope{Replay: &replayRequest{replayKey: replayKey{SessionID: id}, Uploaded: true, Size: 123}}); err != nil {
		t.Fatal(err)
	}
	const firstDay, secondDay = "2024-12-31/" + id, "2025-01-01/" + id
	locations := map[string]string{
		id:                               filepath.Join(store.legacyDir, id),
		firstDay:                         filepath.Join(store.legacyDir, firstDay),
		secondDay:                        filepath.Join(store.legacyDir, secondDay),
		"v5/" + firstDay:                 filepath.Join(store.legacyDir, "v5", firstDay),
		"session_recordings/" + firstDay: filepath.Join(store.recordingsDir, firstDay),
	}
	nested := "v5/" + firstDay
	if err := spool.put(envelope{Replay: &replayRequest{replayKey: replayKey{SessionID: id, Path: nested}, Uploaded: true, Size: 456}}); err != nil {
		t.Fatal(err)
	}
	for _, path := range locations {
		if err = os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err = p.recoverReplays(); err != nil {
		t.Fatal(err)
	}
	// A flat archive with the same ID must get its own request and cleanup.
	archive := id + ".cast.gz"
	locations[archive] = filepath.Join(store.legacyDir, archive)
	if err = os.WriteFile(locations[archive], nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = p.recoverReplays(); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(spool.dir, "*.json"))
	if err != nil || len(files) != len(locations) {
		t.Fatalf("outbox entries %v: %v", files, err)
	}
	got := map[string]*replayRequest{}
	for _, file := range files {
		entry, err := readEnvelope(file)
		if err != nil || entry.Replay == nil {
			t.Fatal(file, err)
		}
		got[entry.Replay.Path] = entry.Replay
	}
	if old := got[id]; old == nil || !old.Uploaded || old.Size != 123 {
		t.Fatal("lost legacy upload checkpoint", old)
	}
	if old := got[nested]; old == nil || !old.Uploaded || old.Size != 456 {
		t.Fatal("lost nested V5 upload checkpoint", old)
	}
	for key, path := range locations {
		req := got[key]
		if req == nil {
			t.Fatal("missing replay", path)
		}
		if _, err = os.Stat(path); err != nil {
			t.Fatal("another cleanup removed this replay", path, err)
		}
		if err = store.remove(req.replayKey); err != nil {
			t.Fatal(err)
		}
		if _, err = os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("replay not removed", path, err)
		}
	}
}

func TestRejectLegacyOutboxAndConcurrentOwner(t *testing.T) {
	dir := t.TempDir()
	spool, err := newOutbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.close()
	if other, err := newOutbox(dir); err == nil {
		other.close()
		t.Fatal("two owners accepted")
	}
	replays, err := newReplayStore(spool.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(dir, "pending.json")
	if err := os.WriteFile(legacy, []byte(`{"version":1,"forward":{"id":"old"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	p := &CoreProvider{spool: spool, replays: replays}
	if err := p.recoverReplays(); !errors.Is(err, errLegacyOutbox) {
		t.Fatalf("legacy cleanup: %v", err)
	}
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replays.legacyDir, "old.cast"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := p.recoverReplays(); !errors.Is(err, errLegacyOutbox) {
		t.Fatalf("legacy replay: %v", err)
	}
}
