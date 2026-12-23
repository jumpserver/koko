package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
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
	lastWrite := g.created.Add(2 * time.Minute)
	if err := os.Chtimes(filepath.Join(localDir, g.ID+".cast"), lastWrite, lastWrite); err != nil {
		t.Fatal(err)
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
	if err != nil || entry.Replay == nil || *entry.Replay != *req {
		t.Fatal(entry.Replay, err)
	}
	if entry.Finish == nil || !entry.Finish.Recovered || entry.Finish.DateEnd != lastWrite.Unix() {
		t.Fatal("lost recovery close metadata", entry.Finish)
	}
	dir, err := p.replays.prepare(entry.Replay)
	if err != nil {
		t.Fatal(err)
	}
	var targets []string
	_, err = uploadPreparedReplay(dir, func(_, target string) error { targets = append(targets, target); return nil })
	if err != nil || len(targets) != 2 || targets[0] != "2024-12-31/session/session.0.part.cast.gz" || targets[1] != "2024-12-31/session/session.replay.json" {
		t.Fatalf("targets %v: %v", targets, err)
	}
}

func TestDeliverFinishOnlyClosesOpenSession(t *testing.T) {
	for _, recovered := range []bool{true, false} {
		core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var data map[string]any
			if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
				t.Error(err)
			}
			if r.Method != http.MethodPatch || r.URL.Query().Get("is_finished") != "false" || data["is_finished"] != true {
				t.Error(r.Method, r.URL, data)
			}
			if value, ok := data["is_success"]; (recovered && ok) || (!recovered && value != true) {
				t.Error("incorrect connection result", data)
			}
			if recovered {
				w.WriteHeader(http.StatusNotFound) // A closed session no longer matches.
			} else {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("{}"))
			}
		}))
		client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
		if err != nil {
			t.Fatal(err)
		}
		p := CoreProvider{client: client}
		e := envelope{Finish: &finishRequest{SessionID: "session", DateEnd: 100, Recovered: recovered, Connected: !recovered}}
		err = p.deliver(t.Context(), &e, nil)
		core.Close()
		if err != nil || e.Finish != nil {
			t.Fatal(e.Finish, err)
		}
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
	req := &replayRequest{SessionID: id, Path: id + ".cast.gz"}
	archive, err := store.prepare(req)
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

	// A pre-V5 checkpoint and a V5 recording can have the same session ID.
	const id = "session"
	const archive = id + ".cast.gz"
	const day = "2024-12-31"
	const recording = "session_recordings/" + day + "/" + id
	locations := map[string]string{
		archive:   filepath.Join(store.legacyDir, archive),
		recording: filepath.Join(store.recordingsDir, day, id),
	}
	if err := spool.put(envelope{Replay: &replayRequest{SessionID: id, Uploaded: true, Size: 123}}); err != nil {
		t.Fatal(err)
	}
	// A checkpoint with the wrong session ID must not claim the V5 recording.
	if err := spool.write("mismatched.json", envelope{Replay: &replayRequest{SessionID: "other", Path: recording}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(locations[archive], nil, 0600); err != nil {
		t.Fatal(err)
	}
	ignored := filepath.Join(store.legacyDir, "v5", day, id)
	for _, path := range []string{filepath.Join(store.recordingsDir, day, id), ignored} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.recoverReplays(); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(spool.dir, "*.json"))
	if err != nil || len(files) != len(locations)+1 {
		t.Fatalf("outbox entries %v: %v", files, err)
	}
	got := map[string]*replayRequest{}
	for _, file := range files {
		entry, err := readEnvelope(file)
		if filepath.Base(file) == "mismatched.json" {
			if !errors.Is(err, errInvalidReplayPath) {
				t.Fatal("accepted a path belonging to another session", err)
			}
			continue
		}
		if err != nil || entry.Replay == nil {
			t.Fatal(file, err)
		}
		got[entry.Replay.Path] = entry.Replay
	}
	if old := got[archive]; old == nil || !old.Uploaded || old.Size != 123 {
		t.Fatal("lost legacy upload checkpoint", old)
	}
	for key, path := range locations {
		req := got[key]
		if req == nil {
			t.Fatal("missing replay", path)
		}
		if _, err = os.Stat(path); err != nil {
			t.Fatal("another cleanup removed this replay", path, err)
		}
		if err = store.remove(req); err != nil {
			t.Fatal(err)
		}
		if _, err = os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("replay not removed", path, err)
		}
	}
	if _, err := os.Stat(ignored); err != nil {
		t.Fatal("cleanup touched an unrelated directory", err)
	}
	if _, err := store.diskPath(&replayRequest{SessionID: id, Path: "v5/" + day + "/" + id}); err == nil {
		t.Fatal("accepted a V5 path outside session_recordings")
	}
}

func TestReplayRetryMatchesTransferByPath(t *testing.T) {
	current := replayRequest{SessionID: "session", Path: "session_recordings/2024-12-31/session", Uploaded: true}
	transfer := &replayTransfer{request: current, done: make(chan struct{})}
	close(transfer.done)
	p := CoreProvider{replays: &replayStore{transfer: transfer}, options: Options{RequestTimeout: time.Second}}
	req := &replayRequest{SessionID: current.SessionID, Path: "session.cast.gz"}
	if err := p.deliverReplay(context.Background(), req, nil); err == nil {
		t.Fatal("legacy request collected the V5 transfer")
	}
	req.Path = current.Path
	if err := p.deliverReplay(context.Background(), req, nil); err != nil || !req.Uploaded {
		t.Fatal("retry did not collect the upload result", err)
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

func TestRecoveredArchiveConfirmationEligibility(t *testing.T) {
	const id = "246ad002-9e79-4e07-ad48-51927bda72d5"
	for name, change := range map[string]func(*envelope){
		"eligible":        nil,
		"V5":              func(e *envelope) { e.Replay.Path = "session_recordings/2026-12-01/" + id },
		"live close":      func(e *envelope) { e.Finish.Recovered = false },
		"command":         func(e *envelope) { e.Command = &model.Command{SessionID: id} },
		"lifecycle":       func(e *envelope) { e.Lifecycle = &lifecycleRequest{SessionID: id} },
		"ticket":          func(e *envelope) { e.TicketCancel = &model.ReqInfo{} },
		"another finish":  func(e *envelope) { e.Finish.SessionID = "other" },
		"awaiting upload": func(e *envelope) { e.Replay.Uploaded = false },
		"confirmed":       func(e *envelope) { e.Replay.Confirmed = true },
		"noncanonical ID": func(e *envelope) {
			const short = "246ad0029e794e07ad4851927bda72d5"
			e.Replay.SessionID, e.Replay.Path, e.Finish.SessionID = short, short+".cast.gz", short
		},
	} {
		e := envelope{
			Replay: &replayRequest{SessionID: id, Path: id + ".cast.gz", Uploaded: true},
			Finish: &finishRequest{SessionID: id, Recovered: true},
		}
		if change != nil {
			change(&e)
		}
		if e.isRecoveredArchiveConfirmation() != (change == nil) {
			t.Errorf("%s: incorrect hold eligibility", name)
		}
	}
}

func TestRecoveredLegacyReplayHoldAndResume(t *testing.T) {
	const id = "246ad002-9e79-4e07-ad48-51927bda72d5"
	const missing = `{"code":"object_does_not_exist"}`
	const empty = `{"count":0,"results":[]}`
	const present = `{"count":1,"results":[{"id":"` + id + `"}]}`
	const missingSize = `{"id":"` + id + `","has_replay":true}`
	replies := []struct {
		name        string
		patchStatus int
		patchBody   string
		listStatus  int
		listBody    string
	}{
		{"temporary failure", 503, "{}", 0, ""},
		{"bare 404", 404, "{}", 0, ""},
		{"forbidden", 403, missing, 0, ""},
		{"unverified 200", 200, "{}", 0, ""},
		{"missing replay size", 200, missingSize, 0, ""},
		{"wrong replay size", 200, `{"id":"` + id + `","has_replay":true,"replay_size":1}`, 0, ""},
		{"lookup failed", 404, missing, 503, "{}"},
		{"session visible", 404, missing, 200, present},
		{"incomplete lookup", 404, missing, 200, `{"results":[]}`},
		{"null results", 404, missing, 200, `{"count":0,"results":null}`},
		{"absent", 404, missing, 200, empty},
		{"confirmed", 200, "", 0, ""},
	}
	var stage, uploads, patches, lookups, finishes, commands atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := replies[stage.Load()]
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-Test-Component") != "replay-test" {
			t.Error("request did not use the configured component client")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == service.TerminalConfigURL:
		case r.Method == http.MethodPost && r.URL.Path == service.SessionListURL+id+"/replay/":
			uploads.Add(1)
		case r.Method == http.MethodPost && r.URL.Path == service.SessionCommandURL:
			commands.Add(1)
		case r.Method == http.MethodPatch && r.URL.Path == service.SessionListURL+id+"/":
			if r.URL.Query().Get("is_finished") == "false" {
				finishes.Add(1)
				break
			}
			patches.Add(1)
			var ack struct {
				ID        string `json:"id"`
				HasReplay bool   `json:"has_replay"`
				Size      int64  `json:"replay_size"`
			}
			if err := json.NewDecoder(r.Body).Decode(&ack); err != nil || !ack.HasReplay || ack.Size <= 1 {
				t.Errorf("unexpected replay confirmation: %+v, %v", ack, err)
			}
			if reply.name == "confirmed" {
				ack.ID = id
				_ = json.NewEncoder(w).Encode(ack)
				return
			}
			w.WriteHeader(reply.patchStatus)
			_, _ = io.WriteString(w, reply.patchBody)
			return
		case r.Method == http.MethodGet && r.URL.Path == service.SessionListURL:
			lookups.Add(1)
			q := r.URL.Query()
			if q.Get("id") != id || q.Get("limit") != "1" || q.Get("fields_size") != "mini" || reply.listStatus == 0 {
				t.Errorf("%s: unexpected lookup %s", reply.name, r.URL)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(reply.listStatus)
			_, _ = io.WriteString(w, reply.listBody)
			return
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		_, _ = io.WriteString(w, "{}")
	}))
	defer server.Close()
	client, err := service.NewAuthJMService(service.JMSCoreHost(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	client.SetHeader("X-Test-Component", "replay-test")
	diagnostics := map[string]int{}
	options := Options{SpoolDir: t.TempDir(), OnError: func(err error) { diagnostics[err.Error()]++ }}
	p, err := NewCoreProvider(client, options)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.spool.close() }()

	source := filepath.Join(p.replays.legacyDir, id+".cast")
	const journal = "{\"version\":2,\"timestamp\":123}\n[1,\"o\",\"1\"]\n"
	if err := os.WriteFile(source, []byte(journal), 0600); err != nil {
		t.Fatal(err)
	}
	if err := p.recoverReplays(); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(p.spool.dir, "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("recovery entries %v: %v", files, err)
	}
	active, held := files[0], files[0]+".session-not-visible"
	archive, err := os.ReadFile(source + ".gz")
	if err != nil {
		t.Fatal(err)
	}
	var legacy []byte
	checkPending := func(path string) {
		t.Helper()
		e, err := readEnvelope(path)
		if err != nil || e.Replay == nil || !e.Replay.Uploaded || e.Replay.Confirmed || e.Replay.Size != int64(len(archive)) ||
			e.Finish == nil || !e.Finish.Recovered || e.Finish.SessionID != id {
			t.Fatalf("expected an uploaded, unconfirmed recovery at %s: %+v, %v", path, e, err)
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, legacy) {
			t.Fatalf("legacy checkpoint bytes changed: %v", err)
		}
		plain, err := os.ReadFile(source)
		if err != nil || string(plain) != journal {
			t.Fatalf("journal changed: %v", err)
		}
		got, err := os.ReadFile(source + ".gz")
		if err != nil || !bytes.Equal(got, archive) {
			t.Fatalf("archive changed: %v", err)
		}
	}
	absent := func(path string) {
		t.Helper()
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be absent, got %v", path, err)
		}
	}
	if err := p.spool.put(envelope{Command: &model.Command{SessionID: "other", RiskLevel: model.NormalLevel}}); err != nil {
		t.Fatal(err)
	}
	// The first flush uploads the cast and persists its size before confirmation.
	p.flush(t.Context())
	checkpoint, err := os.ReadFile(active)
	if err != nil {
		t.Fatal(err)
	}
	// Earlier queues recorded the session ID without an explicit archive path.
	legacy = bytes.Replace(checkpoint, []byte(`,"path":"`+id+`.cast.gz"`), nil, 1)
	if bytes.Equal(legacy, checkpoint) {
		t.Fatal("missing path in checkpoint fixture")
	}
	if err := os.WriteFile(active, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	checkPending(active)
	for i, reply := range replies[1 : len(replies)-2] {
		stage.Store(int32(i + 1))
		before := lookups.Load()
		p.flush(t.Context())
		checkPending(active)
		absent(held)
		var want int32
		if reply.listStatus != 0 {
			want = 1
		}
		if lookups.Load()-before != want {
			t.Fatalf("%s: unexpected lookup count", reply.name)
		}
	}
	if uploads.Load() != 1 || finishes.Load() != 0 || commands.Load() != 1 {
		t.Fatalf("uploads=%d finishes=%d independent commands=%d", uploads.Load(), finishes.Load(), commands.Load())
	}

	clear(diagnostics)
	stage.Store(int32(len(replies) - 2))
	if err := os.WriteFile(held, []byte("prior marker"), 0600); err != nil {
		t.Fatal(err)
	}
	p.flush(t.Context())
	checkPending(active)
	if len(diagnostics) != 1 || diagnostics["audit_spool_checkpoint_failed"] != 1 {
		t.Fatalf("unexpected collision diagnostic: %v", diagnostics)
	}
	if data, err := os.ReadFile(held); err != nil || string(data) != "prior marker" {
		t.Fatalf("existing marker overwritten: %q, %v", data, err)
	}
	if err := os.Remove(held); err != nil {
		t.Fatal(err)
	}
	p.flush(t.Context())
	checkPending(held)
	absent(active)
	if err := p.spool.close(); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(options.SpoolDir, "unrelated.json.session-not-visible")
	if err := os.WriteFile(bad, []byte("unreadable checkpoint"), 0600); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewCoreProvider(client, options)
	if err != nil {
		t.Fatal(err)
	}
	p = restarted
	if err := p.spool.put(envelope{Command: &model.Command{SessionID: "after-restart", RiskLevel: model.NormalLevel}}); err != nil {
		t.Fatal(err)
	}
	before := patches.Load()
	p.flush(t.Context())
	if files, err := filepath.Glob(filepath.Join(p.spool.dir, "*.json")); err != nil || len(files) != 0 || patches.Load() != before {
		t.Fatalf("restart requeued held replay: %v, %v", files, err)
	}
	checkPending(held)
	if data, err := os.ReadFile(bad); err != nil || string(data) != "unreadable checkpoint" || commands.Load() != 2 {
		t.Fatalf("restart altered unrelated checkpoint or blocked commands: %v, commands=%d", err, commands.Load())
	}
	if err := os.Rename(held, active); err != nil {
		t.Fatal(err)
	}
	stage.Store(int32(len(replies) - 1))
	p.flush(t.Context())
	absent(source)
	absent(source + ".gz")
	absent(active)
	absent(held)
	if len(diagnostics) != 3 || diagnostics["audit_recovered_legacy_replay_held"] != 1 || diagnostics["audit_held_legacy_replay_invalid"] != 1 {
		t.Fatalf("unexpected hold or restart diagnostics: %v", diagnostics)
	}
	if uploads.Load() != 1 || finishes.Load() != 1 || patches.Load() != before+1 {
		t.Fatalf("restored delivery: uploads=%d finishes=%d patches=%d", uploads.Load(), finishes.Load(), patches.Load()-before)
	}
}
