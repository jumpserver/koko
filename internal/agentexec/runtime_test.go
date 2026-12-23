package agentexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jumpserver/koko/internal/assetexec"
	"github.com/jumpserver/koko/sdk-go/service"
)

type coreFunc func(context.Context, string, any, any) error

func (f coreFunc) Call(ctx context.Context, path string, body, out any) error {
	return f(ctx, path, body, out)
}
func respond(out, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func TestIntrospectionDeclaresExecutorCapabilities(t *testing.T) {
	r := &Runtime{core: coreFunc(func(_ context.Context, path string, body, out any) error {
		values := body.(map[string]any)
		capabilities := values["capabilities"].(map[string]any)
		protocols := capabilities["protocols"].(map[string]string)
		if path != "introspect/" || capabilities["version"] != 1 || protocols["ssh"] != "shell" || protocols["winrm"] != "pipeline" || protocols["k8s"] != "process" || protocols["sftp"] != "files" || len(protocols) != 14 {
			t.Fatalf("invalid executor capabilities: %v", capabilities)
		}
		for _, protocol := range []string{"mysql", "mariadb", "postgresql", "sqlserver", "oracle", "db2", "dameng", "clickhouse", "redis", "mongodb"} {
			if protocols[protocol] != "database" {
				t.Fatalf("missing database executor capability: %s", protocol)
			}
		}
		delete(protocols, "ssh")
		return respond(out, Principal{ContextToken: "context", UserID: "user", ClientID: "client", Resource: "https://mcp.example/mcp", AllOrganizations: true})
	})}
	if _, err := r.Introspect(context.Background(), "token", "https://mcp.example/mcp"); err != nil {
		t.Fatal(err)
	}
	if assetexec.ProtocolMode("ssh") != "shell" || assetexec.ProtocolMode("unknown") != "" {
		t.Fatal("capability declaration changed the adapter registry")
	}
}

func TestHandoffClaimsOnceAndWaitsForRealTerminal(t *testing.T) {
	j, err := OpenJournal(t.TempDir(), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	a := Action{ID: "handoff", ActionID: "handoff", SessionID: "session", Kind: "open_terminal", Status: "queued", Request: map[string]any{}}
	if err = j.PutAction(a, "capability"); err != nil {
		t.Fatal(err)
	}
	claims := 0
	link := "/core/custom-handoff/?action=handoff"
	r := &Runtime{journal: j, running: make(chan struct{}, 1)}
	r.core = coreFunc(func(ctx context.Context, path string, body, out any) error {
		switch {
		case strings.HasSuffix(path, "/authorize/"):
			return respond(out, a)
		case strings.HasSuffix(path, "/claim/"):
			claims++
			return respond(out, map[string]any{"id": a.ID, "status": "dispatching", "claimed": true, "handoff_url": link})
		default:
			t.Fatalf("unexpected Core operation %s", path)
			return nil
		}
	})
	p := Principal{UserID: "user", ClientID: "client"}
	s := &liveSession{owner: owner(p), info: Session{ID: "session", Status: "failed", SessionToken: "capability"}, gate: make(chan struct{}, 1)}
	r.sessions = map[string]*liveSession{"session": s}
	if _, err := r.getSession(p, s.info.ID, true); err == nil {
		t.Fatal("failed automatic connection accepted asset execution")
	}
	if _, err := r.getSession(p, s.info.ID, false); err != nil {
		t.Fatal("failed automatic connection blocked human handoff", err)
	}
	r.run(context.Background(), a, s)
	r.run(context.Background(), a, s)
	rec, err := j.Action(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if claims != 1 || rec.Action.Status != "awaiting_input" || rec.Action.Result["requires_user"] != true {
		t.Fatalf("handoff falsely completed or replayed: claims=%d status=%s", claims, rec.Action.Status)
	}
	if got := rec.Action.Result["handoff_url"]; got != link {
		t.Fatalf("Core handoff link was not preserved: %v", got)
	}
	if got := normalizeToolResult(rec.Action, "https://jumpserver.test").(Action).Result["handoff_url"]; got != "https://jumpserver.test"+link {
		t.Fatalf("HTTP presentation did not complete the handoff link: %v", got)
	}
	events, err := j.Pending(8)
	if err != nil || len(events) != 1 || events[0].State != "awaiting_input" {
		t.Fatal("handoff emitted invalid execution evidence", err)
	}
	s.closing = true
	if _, err := r.getSession(p, s.info.ID, false); err == nil {
		t.Fatal("human handoff reopened a closing session")
	}
}

func TestCoreCancellationDoesNotProduceConflictingFinalEvent(t *testing.T) {
	j, err := OpenJournal(t.TempDir(), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	a := Action{ID: "cancel", SessionID: "session", Kind: "execute_command", Status: "queued"}
	if err = j.PutAction(a, "capability"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Runtime{journal: j, jobs: map[string]context.CancelFunc{a.ID: cancel}}
	r.core = coreFunc(func(_ context.Context, path string, body, out any) error {
		a.Status = "cancelled"
		return respond(out, a)
	})
	if _, err = r.Cancel(ctx, Principal{ContextToken: "owner"}, a.ID); err != nil {
		t.Fatal(err)
	}
	r.finish(a.ID, "rejected", map[string]any{"error": "worker observed cancellation"})
	events, err := j.Pending(8)
	if err != nil || len(events) != 0 {
		t.Fatal("Core cancellation was echoed as a conflicting event", err)
	}
	rec, _ := j.Action(a.ID)
	if rec.Action.Status != "cancelled" || ctx.Err() == nil {
		t.Fatal("cancellation did not preserve final state and stop worker")
	}
}

func TestSessionQueueLeavesCapacityForOtherSessions(t *testing.T) {
	r := fileTestRuntime(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.running = make(chan struct{}, 1)
		r.core = coreFunc(func(_ context.Context, path string, _ any, out any) error {
			id := strings.Split(path, "/")[1]
			return respond(out, map[string]any{"id": id, "status": "queued", "claimed": true})
		})
		blocked := &liveSession{info: Session{ID: "busy"}, gate: make(chan struct{}, 1)}
		blocked.gate <- struct{}{}
		other := &liveSession{info: Session{ID: "other"}, gate: make(chan struct{}, 1)}
		for _, s := range []*liveSession{blocked, other} {
			a := Action{ID: s.info.ID, SessionID: s.info.ID, Kind: "open_terminal", Status: "queued"}
			if err := r.journal.PutAction(a, "capability"); err != nil {
				t.Fatal(err)
			}
			go r.run(ctx, a, s)
			synctest.Wait()
			if s == blocked && len(r.running) != 0 {
				t.Fatal("waiting on one session consumed global execution capacity")
			}
		}
		rec, err := r.journal.Action("other")
		if err != nil || rec.Action.Status != "awaiting_input" {
			t.Fatal("an unrelated session could not run while the first session was busy", err)
		}
		cancel()
		synctest.Wait()
	})
}

func TestConfiguredCapacityAboveLegacyCeilings(t *testing.T) {
	for _, journalBytes := range []int64{0, 4 << 30} {
		r, err := New(coreFunc(func(context.Context, string, any, any) error { return nil }), &service.JMService{}, Options{
			Directory: t.TempDir(), MaxSessions: 1024, MaxPending: 512, MaxRunning: 128, JournalBytes: journalBytes, MaxStagedFiles: 512,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		want := journalBytes
		if want == 0 {
			want = 1 << 30
		}
		if r.journal.maxBytes != want {
			t.Fatalf("journal capacity: got %d, want %d", r.journal.maxBytes, want)
		}
	}
}

func TestUnlimitedSessionsStillRequireCoreAuthorization(t *testing.T) {
	r := fileTestRuntime(t)
	p := Principal{UserID: "user", ClientID: "client"}
	r.sessions = map[string]*liveSession{"existing": {owner: owner(p), key: "existing"}}
	denied := errors.New("Core denied the connection")
	calls := 0
	r.core = coreFunc(func(context.Context, string, any, any) error {
		calls++
		return denied
	})
	r.opts.MaxSessions = 1
	if _, err := r.Connect(context.Background(), p, "asset", "account", "ssh", "new", ""); err == nil || toolError(err).Code != "capacity_exceeded" || calls != 0 {
		t.Fatal("configured session count limit was not enforced")
	}
	r.opts.MaxSessions = 0
	if _, err := r.Connect(context.Background(), p, "asset", "account", "ssh", "new", ""); !errors.Is(err, denied) || calls != 1 {
		t.Fatal("unlimited sessions bypassed Core authorization", err)
	}
}

func TestQueueTimeoutAndExecutionBudget(t *testing.T) {
	r := fileTestRuntime(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.ctx, r.opts.MaxPending, r.opts.QueueTimeout = ctx, 1, time.Second
		r.jobs = make(map[string]context.CancelFunc)
		r.running = make(chan struct{}, 1)
		r.core = coreFunc(func(ctx context.Context, path string, _ any, out any) error {
			if strings.HasSuffix(path, "/claim/") {
				time.Sleep(2 * time.Second)
				if ctx.Err() != nil {
					t.Fatal("queue deadline cancelled execution after dispatch")
				}
				return respond(out, map[string]any{"claimed": true, "handoff_url": "/core/handoff/"})
			}
			return respond(out, Action{Status: "queued"})
		})
		for _, blocked := range []bool{true, false} {
			id := "execute"
			if blocked {
				id = "wait"
			}
			s := &liveSession{info: Session{ID: id}, gate: make(chan struct{}, 1)}
			if blocked {
				s.gate <- struct{}{}
			}
			a := Action{ID: id, SessionID: id, Kind: "open_terminal", Status: "queued"}
			if err := r.journal.PutAction(a, "capability"); err != nil {
				t.Fatal(err)
			}
			if err := r.enqueue(a, s); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if blocked {
				if err := r.enqueue(Action{ID: "extra"}, s); err == nil || toolError(err).Code != "capacity_exceeded" {
					t.Fatal("full queue did not return a capacity error")
				}
			}
			time.Sleep(3 * time.Second)
			synctest.Wait()
			record, err := r.journal.Action(id)
			wanted := "awaiting_input"
			if blocked {
				wanted = "expired"
			}
			if err != nil || record.Action.Status != wanted || len(r.jobs) != 0 {
				t.Fatalf("queue completion: status=%s expected=%s jobs=%d error=%v", record.Action.Status, wanted, len(r.jobs), err)
			}
		}
	})
}

func TestCommandApprovalRetriesOnlyAuthorize(t *testing.T) {
	r := fileTestRuntime(t)
	r.running = make(chan struct{}, 1)
	a := Action{ID: "cmd", SessionID: "session", Kind: "execute_command", Status: "accepted"}
	if err := r.journal.PutAction(a, "capability"); err != nil {
		t.Fatal(err)
	}
	s := &liveSession{info: Session{ID: a.SessionID, Status: "active", SessionToken: "capability"},
		connection: &assetexec.Connection{}, gate: make(chan struct{}, 1)}
	synctest.Test(t, func(t *testing.T) {
		checks, claims := 0, 0
		r.core = coreFunc(func(_ context.Context, path string, _ any, out any) error {
			switch path {
			case "actions/cmd/authorize/":
				checks++
				switch checks {
				case 1, 3:
					return &CoreError{Status: 503}
				case 2:
					return respond(out, Action{Status: "awaiting_approval"})
				case 4:
					return respond(out, Action{Status: "queued"})
				}
			case "sessions/session/check/":
				return nil
			case "actions/cmd/claim/":
				claims++
				return &CoreError{Status: 503}
			}
			t.Fatalf("unexpected Core call %s", path)
			return nil
		})
		r.run(t.Context(), a, s)
		rec, err := r.journal.Action(a.ID)
		if err != nil || checks != 4 || claims != 1 || rec.Action.Status != "unknown" {
			t.Fatalf("checks=%d claims=%d status=%s err=%v", checks, claims, rec.Action.Status, err)
		}
	})
}

func TestOpenSessionRetriesOnlyApprovalCheck(t *testing.T) {
	r := fileTestRuntime(t)
	s := &liveSession{info: Session{ID: "session", ActionID: "connect", Status: "awaiting_approval"}}
	if err := r.journal.PutAction(Action{ID: "connect", Kind: "connect_asset", Status: "accepted"}, "capability"); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		checks, releases := 0, 0
		r.core = coreFunc(func(_ context.Context, path string, _ any, out any) error {
			switch path {
			case "sessions/session/check/":
				checks++
				switch checks {
				case 1, 2, 3, 6, 7:
					return &CoreError{Status: 503}
				case 4:
					return respond(out, Session{Status: "awaiting_approval"})
				case 5:
					return &CoreError{Status: 429, RetryAfterMS: 3000}
				case 8:
					return respond(out, Session{Status: "ready"})
				}
			case "sessions/session/credentials/":
				releases++
				return &CoreError{Status: 503}
			}
			t.Fatalf("unexpected call %s after %d status checks", path, checks)
			return nil
		})
		r.openSession(t.Context(), s, "")
		if checks != 8 || releases != 1 || s.info.AuthorizationStatus != "ready" {
			t.Fatalf("checks=%d credential requests=%d authorization=%s", checks, releases, s.info.AuthorizationStatus)
		}
		// Two bursts of errors, separated by a normal 2s approval poll.
		if elapsed := time.Since(start); elapsed != (1+2+4+2+3+2+4)*time.Second {
			t.Fatalf("unexpected polling duration %s", elapsed)
		}
	})
}

func TestOpeningSessionCheckStops(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		code, calls  int
		cancel       bool
	}{
		{"retry limit", "awaiting_approval", 503, 4, false},
		{"permission denied", "awaiting_approval", 403, 1, false},
		{"already ready", "ready", 503, 1, false},
		{"cancelled during backoff", "awaiting_approval", 503, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				failure := &CoreError{Status: tc.code}
				r := &Runtime{core: coreFunc(func(context.Context, string, any, any) error {
					calls++
					return failure
				})}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var want error = failure
				if tc.cancel {
					time.AfterFunc(time.Millisecond, cancel)
					want = context.Canceled
				}
				_, err := r.checkOpeningSession(ctx, Session{ID: "session", Status: tc.status})
				if !errors.Is(err, want) || calls != tc.calls {
					t.Fatalf("got err=%v calls=%d, want err=%v calls=%d", err, calls, want, tc.calls)
				}
			})
		})
	}
}

func TestFailedConnectionPreservesBoundedHandoffSession(t *testing.T) {
	r := fileTestRuntime(t)
	r.core = coreFunc(func(_ context.Context, path string, _ any, out any) error {
		if !strings.HasSuffix(path, "/check/") {
			t.Fatal("required human monitoring reached automatic credential release")
		}
		return respond(out, Session{Status: "awaiting_approval", RequiresTerminal: true})
	})
	p := Principal{UserID: "user", ClientID: "client"}
	s := &liveSession{owner: owner(p), info: Session{ID: "session", ActionID: "connect", ExpiresAt: time.Now().Add(time.Minute)}}
	r.sessions = map[string]*liveSession{s.info.ID: s}
	if err := r.journal.PutAction(Action{ID: "connect", Kind: "connect_asset", Status: "queued"}, "capability"); err != nil {
		t.Fatal(err)
	}
	r.openSession(context.Background(), s, "")
	if s.info.Status != "failed" || s.closing || s.connection != nil {
		t.Fatal("failed automatic connection discarded its logical handoff session")
	}
	if _, err := r.getSession(p, s.info.ID, true); err == nil {
		t.Fatal("failed connection accepted automatic execution")
	}
	if _, err := r.getSession(p, s.info.ID, false); err != nil {
		t.Fatal(err)
	}
	s.info.ExpiresAt = time.Now().Add(-time.Second)
	if _, err := r.getSession(p, s.info.ID, false); err == nil {
		t.Fatal("expired session accepted a human handoff")
	}
}

func TestExpiredSessionCannotExtendIdleLease(t *testing.T) {
	p := Principal{UserID: "user", ClientID: "client"}
	last := time.Now().Add(-time.Minute)
	s := &liveSession{owner: owner(p), info: Session{ID: "expired", Status: "active", ExpiresAt: time.Now().Add(-time.Second)}, lastUsed: last, connection: &assetexec.Connection{}}
	r := &Runtime{sessions: map[string]*liveSession{"expired": s}}
	if _, err := r.getSession(p, "expired", true); err == nil || !s.closing || s.lastUsed != last {
		t.Fatal("expired session was kept alive by another request")
	}
}

func TestSessionOwnershipRequiresSameUserAndClient(t *testing.T) {
	p := Principal{UserID: "user", ClientID: "client"}
	r := &Runtime{sessions: map[string]*liveSession{
		"session": {owner: owner(p), info: Session{ID: "session"}},
	}}
	for _, item := range []struct {
		user, client string
		allowed      bool
	}{{"user", "client", true}, {"other", "client", false}, {"user", "other", false}} {
		_, err := r.getSession(Principal{UserID: item.user, ClientID: item.client}, "session", false)
		if item.allowed != (err == nil) {
			t.Fatal("session ownership no longer isolates users and clients")
		}
	}
}

func TestIdleCleanupRotatesWithoutClosingActiveSessions(t *testing.T) {
	r := &Runtime{sessions: make(map[string]*liveSession), opts: Options{IdleTimeout: time.Minute}}
	now := time.Now()
	for index := range 130 {
		s := &liveSession{info: Session{ID: fmt.Sprintf("session-%03d", index)}, lastUsed: now}
		if index >= 128 {
			s.lastUsed = now.Add(-2 * time.Minute)
		}
		if index == 129 {
			s.active = 1
		}
		r.addSessionLocked(s)
	}
	r.expireIdleSessions()
	if len(r.sessions) != 130 {
		t.Fatal("idle cleanup exceeded its scan budget")
	}
	r.expireIdleSessions()
	if len(r.sessions) != 129 || r.sessions["session-128"] != nil || r.sessions["session-129"] == nil {
		t.Fatal("idle cleanup starved a later session or closed active work")
	}
}

func TestReconciliationContinuesAfterSlowSessionClosure(t *testing.T) {
	r := fileTestRuntime(t)
	for index := range 128 {
		if err := r.journal.PutAction(Action{ID: fmt.Sprintf("completed-%03d", index), Status: "succeeded"}, "capability"); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"first", "later"} {
		if err := r.journal.SaveSession(Session{ID: id, SessionToken: "capability"}); err != nil {
			t.Fatal(err)
		}
	}
	action := Action{ID: "pending", Status: "queued"}
	if err := r.journal.PutAction(action, "capability"); err != nil {
		t.Fatal(err)
	}
	var closed []string
	queries := 0
	r.core = coreFunc(func(ctx context.Context, path string, _ any, out any) error {
		if strings.HasSuffix(path, "/close/") {
			closed = append(closed, path)
			<-ctx.Done()
			return ctx.Err()
		}
		queries++
		return respond(out, action)
	})
	synctest.Test(t, func(t *testing.T) {
		r.reconcile(context.Background())
		r.reconcile(context.Background())
	})
	if len(closed) != 2 || closed[0] == closed[1] || queries != 2 {
		t.Fatalf("slow closure skipped sessions, starved actions or repeated a poll: %v, queries=%d", closed, queries)
	}
}

func TestConnectCancellationStopsOnlyMatchingAttempt(t *testing.T) {
	connecting, stopConnect := context.WithCancel(context.Background())
	defer stopConnect()
	other, stopOther := context.WithCancel(context.Background())
	defer stopOther()
	r := &Runtime{sessions: map[string]*liveSession{
		"session": {info: Session{ID: "session", ActionID: "connect"}, connectCancel: stopConnect},
		"other":   {info: Session{ID: "other", ActionID: "other-connect"}, connectCancel: stopOther},
	}, core: coreFunc(func(_ context.Context, path string, _ any, out any) error {
		if path != "actions/connect/cancel/" {
			t.Fatalf("unexpected cancellation path %s", path)
		}
		return respond(out, Action{ID: "connect", SessionID: "session", Kind: "connect_asset", Status: "dispatching", CancelRequested: true})
	})}
	if _, err := r.Cancel(context.Background(), Principal{ContextToken: "owner"}, "connect"); err != nil {
		t.Fatal(err)
	}
	if connecting.Err() != context.Canceled || other.Err() != nil {
		t.Fatal("connection cancellation was lost or stopped another session")
	}
}

func TestOutboxFailurePreservesEvidenceWithoutBlockingOtherActions(t *testing.T) {
	j, err := OpenJournal(t.TempDir(), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for _, id := range []string{"first", "second"} {
		if err = j.PutAction(Action{ID: id, Status: "queued"}, "capability"); err != nil {
			t.Fatal(err)
		}
		if id == "first" {
			for range 128 {
				if err = j.Append(id, "running", map[string]any{"data": "x"}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err = j.Append(id, "expired", map[string]any{}); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	delivered := map[string]int{}
	blocked := true
	r := &Runtime{journal: j, core: coreFunc(func(_ context.Context, path string, body, out any) error {
		if strings.Contains(path, "first") && blocked {
			return &CoreError{Status: 409, Operation: path}
		}
		mu.Lock()
		if body.(Event).Sequence != uint64(delivered[path]+1) {
			t.Fatal("audit delivery skipped an earlier event")
		}
		delivered[path]++
		mu.Unlock()
		return nil
	})}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r.flush(ctx)
	pending, err := j.Pending(1024)
	if err != nil || len(pending) != 129 || pending[0].ActionID != "first" || len(delivered) != 1 {
		t.Fatal("outbox discarded evidence or blocked another operation", err)
	}
	blocked = false
	r.flush(ctx)
	r.flush(ctx)
	if pending, err = j.Pending(1024); err != nil || len(pending) != 0 || delivered["actions/first/events/"] != 129 {
		t.Fatal("recovered action did not deliver its original evidence in order", err)
	}
}

func TestOutboxDeadlineRotatesPastSlowAction(t *testing.T) {
	r := fileTestRuntime(t)
	for _, id := range []string{"first", "second"} {
		if err := r.journal.PutAction(Action{ID: id, Status: "queued"}, "capability"); err != nil {
			t.Fatal(err)
		}
		if err := r.journal.Append(id, "expired", nil); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		healthy := 0
		r.core = coreFunc(func(ctx context.Context, path string, _, _ any) error {
			if strings.Contains(path, "first") {
				<-ctx.Done()
				return ctx.Err()
			}
			healthy++
			return nil
		})
		r.flush(context.Background())
		r.flush(context.Background())
		if healthy != 1 {
			t.Fatal("a slow action monopolized every delivery deadline")
		}
	})
}
