package x11

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"testing"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
)

var origin = gossh.Marshal(struct {
	Host string
	Port uint32
}{"127.0.0.1", 1234})

// Use separate SSH transports for the user's terminal and the asset.
func x11Pair(t *testing.T, req Request, web *Web, opts Options) (*gossh.ServerConn, *Request, <-chan gossh.NewChannel, func()) {
	t.Helper()
	dial, sessions := testServer(t, SessionHandler)
	ctx := t.Context()
	var incoming <-chan gossh.NewChannel
	if web != nil {
		ctx = WithWeb(ctx, web)
	} else {
		client := dial()
		incoming = client.HandleChannelOpen("x11")
		terminal, err := client.NewSession()
		check(t, err)
		if ok, err := terminal.SendRequest("x11-req", true, gossh.Marshal(req)); err != nil || !ok {
			t.Fatalf("request X11: accepted=%t, err=%v", ok, err)
		}
		check(t, terminal.Shell())
		ctx = <-sessions
	}
	asset := dial()
	remote, err := asset.NewSession()
	check(t, err)
	stop, err := Forward(ctx, asset, remote, opts)
	check(t, err)
	t.Cleanup(stop)
	check(t, remote.Shell())
	remoteCtx := <-sessions
	forwarded := FromContext(remoteCtx)
	if forwarded == nil || forwarded.AuthCookie == FromContext(ctx).AuthCookie {
		t.Fatal("asset did not receive an independent X11 cookie before shell start")
	}
	return remoteCtx.Value(ssh.ContextKeyConn).(*gossh.ServerConn), forwarded, incoming, stop
}

func setupPacket(t *testing.T, req *Request) []byte {
	t.Helper()
	cookie, err := hex.DecodeString(req.AuthCookie)
	if err != nil || len(cookie) != 16 {
		t.Fatal("invalid X11 cookie")
	}
	packet := make([]byte, 48)
	copy(packet, []byte{'l', 0, 11, 0, 0, 0, 18, 0, 16})
	copy(packet[12:], req.AuthProtocol)
	copy(packet[32:], cookie)
	return packet
}

func TestForward(t *testing.T) {
	req := Request{false, "MIT-MAGIC-COOKIE-1", "00112233445566778899aabbccddeeff", 1}
	asset, forwarded, incoming, _ := x11Pair(t, req, nil, Options{})
	if forwarded.ScreenNumber != req.ScreenNumber {
		t.Fatal("wrong screen number")
	}
	clientSetup, assetSetup := setupPacket(t, &req), setupPacket(t, forwarded)
	if _, err := readSetup(bytes.NewReader(clientSetup), assetSetup[32:]); err == nil {
		t.Fatal("accepted the client cookie on the asset connection")
	}
	// Echo the setup back through the reverse channel to exercise both directions.
	go func() {
		ch := <-incoming
		if ch == nil {
			return
		}
		if !bytes.Equal(ch.ExtraData(), origin) {
			_ = ch.Reject(gossh.Prohibited, "wrong origin")
			return
		}
		if conn, _, err := ch.Accept(); err == nil {
			defer conn.Close()
			_, _ = io.CopyN(conn, conn, 48)
		}
	}()
	conn, _, err := asset.OpenChannel("x11", origin)
	check(t, err)
	defer conn.Close()
	if _, err := conn.Write(assetSetup); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 48)
	if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, clientSetup) {
		t.Fatalf("X11 setup did not round trip with the client's cookie: %v", err)
	}
}

func TestWebShellWithoutX11Reply(t *testing.T) {
	dial, _ := testServer(t, func(_ *ssh.Server, _ *gossh.ServerConn, ch gossh.NewChannel, _ ssh.Context) {
		conn, requests, err := ch.Accept()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		// Ignore X11 but accept a normal interactive shell on the same channel.
		if req := <-requests; req == nil || req.Type != "x11-req" || req.WantReply {
			t.Error("expected a no-reply X11 request before the PTY")
			return
		}
		for req := range requests {
			_ = req.Reply(req.Type == "pty-req" || req.Type == "shell", nil)
		}
	})
	client := dial()
	session, err := client.NewSession()
	check(t, err)
	stop, err := Forward(WithWeb(t.Context(), &Web{}), client, session, Options{})
	check(t, err)
	defer stop()
	check(t, session.RequestPty("xterm", 24, 80, nil))
	check(t, session.Shell())
}

func TestClientInputPause(t *testing.T) {
	setup := []byte{1, 0, 11, 0, 0, 0, 0, 0}
	reply, key, expose := make([]byte, 36), make([]byte, 32), make([]byte, 32)
	reply[0], reply[4], key[0], expose[0] = 1, 1, 2, 12
	src := bytes.Join([][]byte{setup, reply, key, expose, key}, nil)
	var dst bytes.Buffer
	keys := 0
	copyClientEvents(&dst, bytes.NewReader(src), 'l', func(active bool) error {
		if active {
			keys++
			if keys == 1 {
				return context.Canceled
			}
		}
		return nil
	})
	if keys != 2 || !bytes.Equal(dst.Bytes(), bytes.Join([][]byte{setup, reply, expose, key}, nil)) {
		t.Fatal("paused keyboard input or idle activity leaked across X11 events")
	}
}
