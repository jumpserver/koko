package commandcontrol

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

type testPolicy struct {
	authorize func(context.Context, Request) (Decision, error)
	results   chan Result
}

func (p testPolicy) Authorize(ctx context.Context, req Request) (Decision, error) {
	return p.authorize(ctx, req)
}

func (p testPolicy) Report(_ context.Context, result Result) error {
	p.results <- result
	return nil
}

func TestSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	parent, child, err := SocketPair()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.FileConn(child)
	_ = child.Close()
	if err != nil {
		t.Fatal(err)
	}
	request := Request{Kind: KindSQL, Command: "SELECT\n 'a;\\n';", Raw: "SELECT\n :value;"}
	results := make(chan Result, 1)
	policy := testPolicy{func(ctx context.Context, r Request) (Decision, error) {
		if r.Blocked || r.Oversized && r.ID == 3 && r.Command == "" && r.Raw == "" {
			return Decision{ID: r.ID, Action: Allow}, nil
		}
		if r.Command != request.Command || r.Raw != request.Raw {
			return Decision{}, errors.New("command changed")
		}
		d := Decision{ID: r.ID, Action: Allow}
		if r.ID == 1 {
			d.Action = Deny
		}
		return d, nil
	}, results}
	session, terminate := context.WithCancel(ctx)
	defer terminate()
	go func() { _ = Serve(session, parent, policy) }()
	client, err := NewClient(ctx, conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	calls := 0
	run := func(ctx context.Context) error {
		calls++
		RowsReturned(ctx, 0)
		SetSummary(ctx, "a\x1b"+strings.Repeat("界", MaxSummaryBytes))
		return nil
	}
	// Reject the whole oversized command without consuming an ID or invoking policy.
	if err := client.Execute(ctx, Request{Kind: KindSQL, Command: strings.Repeat("a", MaxCommandBytes+1)}, run); err == nil {
		t.Fatal("accepted oversized command")
	}
	if err := client.Execute(ctx, request, run); !errors.Is(err, ErrDenied) {
		t.Fatalf("deny: %v", err)
	}
	checkResult(t, ctx, results, 1, Denied)
	if err := client.Execute(ctx, request, run); err != nil {
		t.Fatal(err)
	}
	result := checkResult(t, ctx, results, 2, Succeeded)
	if result.RowsReturned == nil || *result.RowsReturned != 0 || result.RowsAffected != nil {
		t.Fatalf("unexpected row counts: %+v", result)
	}
	if !strings.HasPrefix(result.Summary, "a ") || !validSummary(result.Summary) || len(result.Summary) < MaxSummaryBytes-2 {
		t.Fatalf("invalid bounded result summary: %q", result.Summary)
	}
	if calls != 1 {
		t.Fatalf("called driver %d times", calls)
	}
	if err := client.Execute(ctx, Request{Kind: KindSQL, Oversized: true, Raw: "partial"}, run); err == nil {
		t.Fatal("accepted partial oversized observation")
	}
	if err := client.Execute(ctx, Request{Kind: KindSQL, Oversized: true}, run); err != nil {
		t.Fatal(err)
	}
	checkResult(t, ctx, results, 3, Succeeded)
	blocked := []CommandKind{KindMeta, KindSQL, KindRedis, KindMongoDB}
	for i, kind := range blocked {
		req := LocalRejection(kind)
		if err := client.Execute(ctx, req, run); !errors.Is(err, ErrDenied) {
			t.Fatalf("%s local rejection: %v", kind, err)
		}
		checkResult(t, ctx, results, uint64(4+i), Denied)
		req.Raw = "private"
		if req.validate() == nil {
			t.Fatal("locally rejected command accepted raw arguments")
		}
	}
	if calls != 2 {
		t.Fatal("local policy rejection reached the driver")
	}
	// Termination cancels the driver's context even while it is mid-query.
	err = client.Execute(ctx, request, func(driverCtx context.Context) error {
		terminate()
		<-driverCtx.Done()
		return driverCtx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("termination: %v", err)
	}
	checkResult(t, ctx, results, uint64(4+len(blocked)), Unknown)
}

func TestApprovalCancellationEndsSession(t *testing.T) {
	for _, reason := range []string{"client cancel", "policy abort", "policy timeout"} {
		t.Run(reason, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			wait, cancelApproval := context.WithCancel(ctx)
			defer cancelApproval()
			parent, child := net.Pipe()
			results := make(chan Result, 1)
			finished := make(chan error, 1)
			policy := testPolicy{func(ctx context.Context, r Request) (Decision, error) {
				switch reason {
				case "client cancel":
					if err := Progress(ctx, "review"); err != nil {
						return Decision{}, err
					}
					<-ctx.Done()
					return Decision{}, ctx.Err()
				case "policy timeout":
					return Decision{}, context.DeadlineExceeded
				default:
					return Decision{ID: r.ID, Action: Abort}, nil
				}
			}, results}
			go func() { finished <- Serve(ctx, parent, policy) }()
			client, err := NewClient(ctx, child, func(string) { cancelApproval() })
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			req := Request{Kind: KindSQL, Command: "select 1"}
			run := func(context.Context) error { t.Fatal("called driver"); return nil }
			if err := client.Execute(wait, req, run); !errors.Is(err, ErrSessionCanceled) || !client.Closed() {
				t.Fatalf("approval cancellation: %v", err)
			}
			checkResult(t, ctx, results, 1, Canceled)
			if err := <-finished; !errors.Is(err, ErrSessionCanceled) {
				t.Fatalf("server: %v", err)
			}
			if err := client.Execute(ctx, req, run); err == nil {
				t.Fatal("reused canceled session")
			}
		})
	}
}

func checkResult(t *testing.T, ctx context.Context, results <-chan Result, id uint64, status ExecutionStatus) Result {
	t.Helper()
	select {
	case r := <-results:
		if r.ID != id || r.Status != status {
			t.Fatalf("unexpected result %+v", r)
		}
		return r
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return Result{}
	}
}

func TestExitAfterAllowAndDuplicate(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		t.Run(fmt.Sprintf("duplicate=%t", duplicate), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			parent, child := net.Pipe()
			defer child.Close()
			results := make(chan Result, 1)
			errs := make(chan error, 1)
			allow := func(_ context.Context, r Request) (Decision, error) {
				return Decision{ID: r.ID, Action: Allow}, nil
			}
			go func() { errs <- Serve(ctx, parent, testPolicy{allow, results}) }()
			if err := handshake(ctx, child, true); err != nil {
				t.Fatal(err)
			}
			auth := message{Type: "authorize", ID: 1, Kind: KindSQL, Command: "select 1"}
			if err := writeMessage(child, auth); err != nil {
				t.Fatal(err)
			}
			if m, err := readMessage(child); err != nil || m.Action != Allow {
				t.Fatalf("decision: %+v %v", m, err)
			}
			if duplicate {
				if err := writeMessage(child, message{Type: "result", ID: 1, Status: Succeeded}); err != nil {
					t.Fatal(err)
				}
				checkResult(t, ctx, results, 1, Succeeded)
				if err := writeMessage(child, auth); err != nil {
					t.Fatal(err)
				}
				if err := <-errs; !errors.Is(err, errProtocol) {
					t.Fatalf("duplicate: %v", err)
				}
			} else {
				_ = child.Close()
				checkResult(t, ctx, results, 1, Unknown)
				if err := <-errs; !errors.Is(err, io.EOF) {
					t.Fatalf("disconnect: %v", err)
				}
			}
		})
	}
}

func TestWireBounds(t *testing.T) {
	payload := `{"version":4,"type":"hello"}`
	frame := append([]byte{0, 0, 0, byte(len(payload))}, payload...)
	if m, err := readMessage(iotest.OneByteReader(bytes.NewReader(frame))); err != nil || m.Type != "hello" {
		t.Fatalf("fragmented frame: %v, %v", m, err)
	}
	frame[bytes.IndexByte(frame, '4')] = '3'
	for _, invalid := range [][]byte{frame, {0xff, 0xff, 0xff, 0xff}, {0, 0, 0, 5, 'a'}} {
		if _, err := readMessage(bytes.NewReader(invalid)); err == nil {
			t.Fatal("accepted malformed frame")
		}
	}
}

func TestMismatchedDecision(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	parent, child := net.Pipe()
	go func() {
		defer parent.Close()
		if handshake(ctx, parent, false) != nil {
			return
		}
		if _, err := readMessage(parent); err != nil {
			return
		}
		_ = writeMessage(parent, message{Type: "decision", ID: 2, Action: Allow})
	}()
	c, err := NewClient(ctx, child, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	run := func(context.Context) error { t.Fatal("called driver"); return nil }
	if err := c.Execute(ctx, Request{Kind: KindSQL, Command: "select 1"}, run); !errors.Is(err, errProtocol) {
		t.Fatalf("mismatch: %v", err)
	}
	if err := c.Execute(ctx, Request{Kind: KindSQL, Command: "select 1"}, run); err == nil {
		t.Fatal("accepted request on broken channel")
	}
}

type editorPolicy struct {
	testPolicy
	offsets chan uint64
}

func (p editorPolicy) Ready(_ context.Context, _ bool, consumed uint64) error {
	p.offsets <- consumed
	return nil
}

func TestEditorOwnershipAndNestedExecution(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	parent, child := net.Pipe()
	results := make(chan Result, 3)
	offsets := make(chan uint64, 2)
	requests := make(chan Request, 3)
	policy := editorPolicy{testPolicy{func(_ context.Context, req Request) (Decision, error) {
		requests <- req
		action := Allow
		if req.Kind == KindMongoOperation {
			action = Deny
		}
		return Decision{ID: req.ID, Action: action}, nil
	}, results}, offsets}
	go func() { _ = Serve(ctx, parent, policy) }()
	client, err := NewClient(ctx, child, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	input := client.EditorInput(strings.NewReader("p"), io.NopCloser(strings.NewReader("ab")))
	defer input.Close()
	var buf [2]byte
	if n, err := input.Read(buf[:]); err != nil || n != 1 || buf[0] != 'p' {
		t.Fatal("login input", n, err)
	}
	if err := client.Ready(ctx, true); err != nil || <-offsets != 0 {
		t.Fatal("initial ownership", err)
	}
	if n, err := input.Read(buf[:]); err != nil || n != 1 || buf[0] != 'a' {
		t.Fatal("editor input", n, err)
	}
	if err := client.Ready(ctx, false); err != nil || <-offsets != 1 {
		t.Fatal("read-ahead claimed the next editor byte", err)
	}
	calls := 0
	op := Request{Kind: KindMongoOperation, Command: `{"ping":1}`, Raw: "ping"}
	run := func(context.Context) error { calls++; return nil }
	if err := client.Execute(ctx, op, run); !errors.Is(err, ErrBusy) {
		t.Fatalf("orphan operation: %v", err)
	}
	var expired context.Context
	err = client.Execute(ctx, Request{Kind: KindMongoDB, Command: "db.runCommand(cmd)"}, func(scope context.Context) error {
		expired = scope
		return client.Execute(scope, op, run)
	})
	if !errors.Is(err, ErrDenied) || calls != 0 {
		t.Fatal("nested driver crossed denial", err, calls)
	}
	first, nested := <-requests, <-requests
	if nested.ParentID != first.ID || nested.ID == first.ID {
		t.Fatal("incorrect nested operation owner")
	}
	checkResult(t, ctx, results, nested.ID, Denied)
	checkResult(t, ctx, results, first.ID, Failed)
	if err := client.Execute(expired, op, run); !errors.Is(err, ErrBusy) || calls != 0 || client.Closed() {
		t.Fatal("expired context reused")
	}
}

func TestRedisUnconfirmedExec(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		t.Run(fmt.Sprintf("malformed=%t", malformed), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			parent, child := net.Pipe()
			defer child.Close()
			results := make(chan Result, 4)
			policy := testPolicy{func(_ context.Context, req Request) (Decision, error) {
				return Decision{ID: req.ID, Action: Allow}, nil
			}, results}
			done := make(chan error, 1)
			go func() { done <- Serve(ctx, parent, policy) }()
			if err := handshake(ctx, child, true); err != nil {
				t.Fatal(err)
			}
			authorize := func(id uint64, command string) {
				t.Helper()
				if err := writeMessage(child, message{Type: "authorize", ID: id, Kind: KindRedis, Command: command}); err != nil {
					t.Fatal(err)
				}
				if m, err := readMessage(child); err != nil || m.Action != Allow {
					t.Fatalf("allow: %v %v", m, err)
				}
			}
			authorize(1, "SET k v")
			if err := writeMessage(child, message{Type: "result", ID: 1, Status: Queued}); err != nil {
				t.Fatal(err)
			}
			checkResult(t, ctx, results, 1, Queued)
			authorize(2, "EXEC\nSET k v")
			if malformed {
				if err := writeMessage(child, message{Type: "result", ID: 2, Status: Succeeded}); err != nil {
					t.Fatal(err)
				}
			} else {
				_ = child.Close()
			}
			checkResult(t, ctx, results, 2, Unknown)
			if r := checkResult(t, ctx, results, 1, Unknown); r.SettledBy != 2 {
				t.Fatalf("unlinked settlement %+v", r)
			}
			want := io.EOF
			if malformed {
				want = errProtocol
			}
			if err := <-done; !errors.Is(err, want) {
				t.Fatalf("EXEC control channel closed with %v", err)
			}
		})
	}
}
