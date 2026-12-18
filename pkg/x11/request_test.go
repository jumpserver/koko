package x11

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testServer(t *testing.T, handler ssh.ChannelHandler) (func() *gossh.Client, <-chan ssh.Context) {
	t.Helper()
	sessions := make(chan ssh.Context, 2)
	server := &ssh.Server{
		MaxTimeout:      20 * time.Second,
		ChannelHandlers: map[string]ssh.ChannelHandler{"session": handler},
		Handler: func(s ssh.Session) {
			sessions <- s.Context()
			<-s.Context().Done()
		},
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-done; err != ssh.ErrServerClosed {
			t.Errorf("SSH server stopped: %v", err)
		}
	})
	dial := func() *gossh.Client {
		t.Helper()
		client, err := gossh.Dial("tcp", listener.Addr().String(), &gossh.ClientConfig{
			User: "user", HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second,
		})
		check(t, err)
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	return dial, sessions
}

func TestSessionRequest(t *testing.T) {
	dial, sessions := testServer(t, SessionHandler)
	client := dial()
	first, err := client.NewSession()
	check(t, err)
	second, err := client.NewSession()
	check(t, err)
	send := func(s *gossh.Session, payload []byte, want bool) {
		t.Helper()
		if ok, err := s.SendRequest("x11-req", true, payload); err != nil || ok != want {
			t.Fatalf("x11-req got %v, %v, want %v", ok, err, want)
		}
	}
	req := Request{true, "MIT-MAGIC-COOKIE-1", "0123456789ABCDEF0123456789abcdef", 1}
	payload := gossh.Marshal(req)
	send(first, payload[:8], false)
	bad := req
	bad.AuthCookie = "x" + req.AuthCookie[1:]
	send(first, gossh.Marshal(bad), false)
	send(first, payload, true)
	send(first, payload, false)

	check(t, second.Shell())
	send(second, payload, false)
	if FromContext(<-sessions) != nil {
		t.Fatal("another session inherited X11 forwarding")
	}
	check(t, first.Start("xclock"))
	ctx := <-sessions
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	if got := FromContext(child); got == nil || *got != req || !allowConnection(child) || allowConnection(ctx) {
		t.Fatal("single-connection request was not shared across child contexts")
	}
	_ = first.Close()
	select {
	case <-child.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("X11 remained active after closing the session channel")
	}
}
