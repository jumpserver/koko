package gateway

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	glider "github.com/gliderlabs/ssh"
	"golang.org/x/crypto/ssh"
)

func TestManagedSVNCLogin(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	var active, ready atomic.Bool
	var submissions atomic.Int32
	challenge := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	response, _ := hex.DecodeString("cb15988006ca0c81bcf3fdefab2c0c58") // independent VNCAuth vector for "testpass"
	server := &glider.Server{
		HostSigners: []glider.Signer{signer},
		RequestHandlers: map[string]glider.RequestHandler{
			"windows-managed-account@jumpvnc": func(glider.Context, *glider.Server, *ssh.Request) (bool, []byte) { return true, []byte(managedAccount) },
		},
		ChannelHandlers: map[string]glider.ChannelHandler{"session": func(_ *glider.Server, _ *ssh.ServerConn, offer ssh.NewChannel, _ glider.Context) {
			ch, reqs, err := offer.Accept()
			if err != nil {
				return
			}
			defer ch.Close()
			req := <-reqs
			if req == nil || req.Type != "subsystem" || !bytes.Equal(req.Payload, ssh.Marshal(struct{ Name string }{"vnc"})) {
				return
			}
			_ = req.Reply(true, nil)
			for _, step := range []struct{ offer, reply []byte }{
				{[]byte("RFB 003.008\n"), []byte("RFB 003.008\n")}, {[]byte{1, 2}, []byte{2}}, {challenge, response},
			} {
				if _, err := ch.Write(step.offer); err != nil {
					return
				}
				got := make([]byte, len(step.reply))
				if _, err := io.ReadFull(ch, got); err != nil {
					return
				}
				if !bytes.Equal(got, step.reply) {
					_, _ = ch.Write([]byte{0, 0, 0, 1})
					return
				}
			}
			_, _ = ch.Write([]byte{0, 0, 0, 0})
			for req := range reqs {
				ok := false
				switch req.Type {
				case "windows-login-supported@jumpvnc":
					ok = true
				case "windows-login-active@jumpvnc":
					ok = bytes.Equal(req.Payload, ssh.Marshal(struct{ Account string }{managedAccount})) && active.Load()
				case "windows-login-ready@jumpvnc":
					ok = ready.Load()
				case "windows-managed-login@jumpvnc":
					if ready.Load() && len(req.Payload) == 0 {
						submissions.Add(1)
						active.Store(true)
						return // simulate a lost reply when Windows switches consoles
					}
				}
				_ = req.Reply(ok, nil)
			}
		}},
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	t.Cleanup(func() {
		server.Close()
		if err := <-done; !errors.Is(err, glider.ErrServerClosed) {
			t.Errorf("SSH server stopped: %v", err)
		}
	})
	client, err := ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{User: "test", HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()), Timeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := prepareManagedDesktop(t.Context(), client, "wrong", "vnc"); !errors.Is(err, errVNCAuth) {
		t.Fatalf("invalid VNC credentials: %v", err)
	}
	if _, err := prepareManagedDesktop(t.Context(), client, "testpass", "vnc"); err == nil || submissions.Load() != 0 {
		t.Fatal("console not ready should reject login")
	}
	ready.Store(true)
	for i := 0; i < 2; i++ {
		ok, err := prepareManagedDesktop(t.Context(), client, "testpass", "vnc")
		if err != nil || !ok || submissions.Load() != 1 {
			t.Fatalf("confirmed managed login: %v, %v, submissions=%d", ok, err, submissions.Load())
		}
	}
	for _, isActive := range []bool{true, false} {
		active.Store(isActive)
		peer, backend := net.Pipe()
		_ = peer.SetDeadline(time.Now().Add(4 * time.Second))
		done := make(chan error, 1)
		go func() {
			defer backend.Close()
			ch, err := openConfirmedDesktop(client, backend, "vnc")
			if ch != nil {
				ch.Close()
			}
			done <- err
		}()
		err := authenticateRFB(peer, nil, "testpass")
		peer.Close()
		bridgeErr := <-done
		if (err == nil) != isActive || (bridgeErr == nil) != isActive || submissions.Load() != 1 {
			t.Fatalf("active=%v guacd=%v bridge=%v", isActive, err, bridgeErr)
		}
	}
}
