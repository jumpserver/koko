package nosql

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/commandcontrol"
	"github.com/redis/go-redis/v9"
)

type redisPolicy func(context.Context, commandcontrol.Request, func(context.Context) error) error

func (p redisPolicy) Execute(ctx context.Context, req commandcontrol.Request, run func(context.Context) error) error {
	return p(ctx, req, run)
}
func (redisPolicy) Closed() bool                      { return false }
func (redisPolicy) Ready(context.Context, bool) error { return nil }

func TestRedisAuthorizesDecodedCommand(t *testing.T) {
	s := &redisSession{}
	var actual commandcontrol.Request
	s.control = redisPolicy(func(_ context.Context, req commandcontrol.Request, _ func(context.Context) error) error {
		actual = req
		return commandcontrol.ErrDenied
	})
	input := `"\x53ET" "two keys" "\x00"`
	if err := s.Execute(t.Context(), io.Discard, input); !errors.Is(err, commandcontrol.ErrDenied) {
		t.Fatalf("expected denial, got %v", err)
	}
	if actual.Command != `SET "two keys" "\x00"` || actual.Raw != input {
		t.Fatalf("unexpected command: %#v", actual)
	}
	binary := "a\x00\v\f\x80 管理员"
	roundTrip, err := redisArgs(redisCommandText([]any{"SET", "key", binary}))
	if err != nil || len(roundTrip) != 3 || roundTrip[2] != binary {
		t.Fatal("canonical command changed binary Redis argument")
	}
	s.control = redisPolicy(func(ctx context.Context, req commandcontrol.Request, run func(context.Context) error) error {
		if !req.Blocked || req.Raw != "" || req.Command != commandcontrol.LocalRejection(commandcontrol.KindRedis).Command {
			t.Fatal("credential-bearing arguments reached the controller")
		}
		return run(ctx)
	})
	if err := s.Execute(t.Context(), io.Discard, `"A\x43L" SETUSER account new-password`); err == nil {
		t.Fatal("credential change reached the driver")
	}
}

func TestLiveManagedRedisTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	backend, err := openRedis(ctx, liveURL(t, "USQL_REDIS_TEST_DSN_FILE"), false)
	if err != nil {
		t.Fatal(err)
	}
	s := backend.(*redisSession)
	defer s.Close()
	key := fmt.Sprintf("usql:control:%d", time.Now().UnixNano())
	defer func() { _ = s.conn.Del(ctx, key).Err() }()
	denied := false
	s.control = redisPolicy(func(ctx context.Context, req commandcontrol.Request, run func(context.Context) error) error {
		if strings.HasPrefix(req.Command, "EXEC\n") {
			if !strings.Contains(req.Command, "\nSET "+key+" forbidden") {
				t.Fatal("EXEC omitted queued command")
			}
			denied = true
			return commandcontrol.ErrDenied
		}
		return run(ctx)
	})
	for _, line := range []string{"MULTI", "SET " + key + " forbidden"} {
		if err = s.Execute(ctx, io.Discard, line); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.Execute(ctx, io.Discard, "EXEC"); !errors.Is(err, commandcontrol.ErrDenied) || !denied {
		t.Fatalf("transaction was not reauthorized: %v", err)
	}
	if n, err := s.conn.Exists(ctx, key).Result(); err != nil || n != 0 || s.multi {
		t.Fatalf("denied transaction reached Redis: %d, %v", n, err)
	}
}

func TestLiveManagedRedisClusterDerivedCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	backend, err := openRedis(ctx, liveURL(t, "USQL_REDIS_CLUSTER_TEST_DSN_FILE"), false)
	if err != nil {
		t.Fatal(err)
	}
	s := backend.(*redisSession)
	defer s.Close()
	// The existing cluster connection can discover masters. Any dial by the
	// new per-node client proves the denied SCAN reached a database driver.
	s.options.Dialer = func(context.Context, string, string) (net.Conn, error) {
		t.Error("denied SCAN reached the node dialer")
		return nil, errors.New("unexpected dial")
	}
	denied := false
	s.control = redisPolicy(func(ctx context.Context, req commandcontrol.Request, run func(context.Context) error) error {
		if req.Kind == commandcontrol.KindRedisOperation && strings.HasPrefix(req.Command, "SCAN ") {
			if req.Command != "SCAN 0 MATCH usql:control:* COUNT 1000" {
				t.Fatalf("unexpected derived command %q", req.Command)
			}
			denied = true
			return commandcontrol.ErrDenied
		}
		return run(ctx)
	})
	if err := s.Execute(ctx, io.Discard, "KEYS usql:control:*"); !errors.Is(err, commandcontrol.ErrDenied) || !denied {
		t.Fatalf("cluster scan was not denied: %v", err)
	}
}

func TestLiveManagedRedisMonitorRevocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	backend, err := openRedis(ctx, liveURL(t, "USQL_REDIS_CLUSTER_TEST_DSN_FILE"), false)
	if err != nil {
		t.Fatal(err)
	}
	s := backend.(*redisSession)
	defer s.Close()
	checks := 0
	s.control = redisPolicy(func(ctx context.Context, req commandcontrol.Request, run func(context.Context) error) error {
		if req.Kind == commandcontrol.KindRedisOperation && req.Command == "CLUSTER SLOTS" {
			checks++
			if checks == 2 {
				return commandcontrol.ErrDenied
			}
		}
		return run(ctx)
	})
	if err := s.Execute(ctx, io.Discard, "MONITOR"); !errors.Is(err, commandcontrol.ErrDenied) || checks != 2 {
		t.Fatalf("revoked topology permission did not stop MONITOR: %v", err)
	}
}

type redisAudit chan commandcontrol.Result

func (a redisAudit) Authorize(_ context.Context, req commandcontrol.Request) (commandcontrol.Decision, error) {
	action := commandcontrol.Allow
	if strings.HasPrefix(req.Command, "EXEC\n") && strings.Contains(req.Command, " forbidden") {
		action = commandcontrol.Deny
	}
	return commandcontrol.Decision{ID: req.ID, Action: action}, nil
}

func (a redisAudit) Report(_ context.Context, r commandcontrol.Result) error {
	a <- r
	return nil
}

type dropRedisWriteReply struct{ noRedisRetry }

func (dropRedisWriteReply) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil && cmd.Name() == "set" {
			return io.EOF
		}
		return err
	}
}

func TestLiveRedisTransactionAudit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	backend, err := openRedis(ctx, liveURL(t, "USQL_REDIS_TEST_DSN_FILE"), false)
	if err != nil {
		t.Fatal(err)
	}
	s := backend.(*redisSession)
	defer s.Close()
	peer := redis.NewClient(s.options)
	defer peer.Close()
	key := fmt.Sprintf("usql:audit:%d", time.Now().UnixNano())
	defer func() { _ = peer.Del(ctx, key).Err() }()

	s.conn.AddHook(dropRedisWriteReply{})
	if err := s.Execute(ctx, io.Discard, "SET "+key+" standalone"); !errors.Is(err, io.EOF) ||
		errors.Is(err, commandcontrol.ErrOutcomeUnknown) || err.Error() != "Redis connection lost; command was not retried: EOF" {
		t.Fatalf("unexpected standalone Redis error: %v", err)
	}
	parent, child := net.Pipe()
	results := make(redisAudit, 8)
	done := make(chan error, 1)
	go func() { done <- commandcontrol.Serve(ctx, parent, results) }()
	client, err := commandcontrol.NewClient(ctx, child, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	s.setCommandControl(client)
	event := func(id, settled uint64, status commandcontrol.ExecutionStatus) commandcontrol.Result {
		t.Helper()
		select {
		case r := <-results:
			if r.Status != status || r.ID != id || r.SettledBy != settled {
				t.Fatalf("unexpected event %+v (want %s id=%d settled_by=%d)", r, status, id, settled)
			}
			return r
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return commandcontrol.Result{}
		}
	}
	var seq uint64
	run := func(input string, status commandcontrol.ExecutionStatus) commandcontrol.Result {
		t.Helper()
		seq++
		err := s.Execute(ctx, io.Discard, input)
		if status == commandcontrol.Denied && !errors.Is(err, commandcontrol.ErrDenied) || err != nil && status != commandcontrol.Denied {
			t.Fatalf("%q: %v", input, err)
		}
		return event(seq, 0, status)
	}
	run("MULTI", commandcontrol.Succeeded)
	write := run("SET "+key+" text", commandcontrol.Queued)
	failure := run("INCR "+key, commandcontrol.Queued)
	missing := run("GET "+key+":absent", commandcontrol.Queued)
	exec := run("EXEC", commandcontrol.Failed)
	if exec.Summary != "succeeded=2 failed=1" {
		t.Fatalf("unexpected EXEC summary %q", exec.Summary)
	}
	event(write.ID, exec.ID, commandcontrol.Succeeded)
	event(failure.ID, exec.ID, commandcontrol.Failed)
	event(missing.ID, exec.ID, commandcontrol.Succeeded)

	run("WATCH "+key, commandcontrol.Succeeded)
	run("MULTI", commandcontrol.Succeeded)
	write = run("SET "+key+" stale", commandcontrol.Queued)
	if err := peer.Set(ctx, key, "fresh", 0).Err(); err != nil {
		t.Fatal(err)
	}
	exec = run("EXEC", commandcontrol.Canceled)
	if exec.Summary != "WATCH conflict" {
		t.Fatalf("unexpected conflict summary %q", exec.Summary)
	}
	event(write.ID, exec.ID, commandcontrol.Canceled)

	for _, finish := range []string{"DISCARD", "EXEC"} {
		run("MULTI", commandcontrol.Succeeded)
		write = run("SET "+key+" forbidden", commandcontrol.Queued)
		status := commandcontrol.Succeeded
		if finish == "EXEC" {
			status = commandcontrol.Denied
		}
		exec = run(finish, status)
		event(write.ID, exec.ID, commandcontrol.Canceled)
	}
	if value, err := peer.Get(ctx, key).Result(); err != nil || value != "fresh" {
		t.Fatalf("value=%q err=%v", value, err)
	}
	s.conn.AddHook(dropRedisWriteReply{})
	if err := s.Execute(ctx, io.Discard, "SET "+key+" applied"); !errors.Is(err, commandcontrol.ErrOutcomeUnknown) {
		t.Fatalf("lost write reply: %v", err)
	}
	seq++
	event(seq, 0, commandcontrol.Unknown)
	if value, err := peer.Get(ctx, key).Result(); err != nil || value != "applied" {
		t.Fatalf("unconfirmed write: value=%q err=%v", value, err)
	}
	run("MULTI", commandcontrol.Succeeded)
	write = run("DEL "+key, commandcontrol.Queued)
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	event(write.ID, 0, commandcontrol.Canceled)
	if err := <-done; !errors.Is(err, io.EOF) {
		t.Fatalf("closed control channel: %v", err)
	}
}
