package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func confirmationAgent(t *testing.T, version, result string) *ssh.Client {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true, ServerVersion: "SSH-2.0-" + version}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			return
		}
		defer raw.Close()
		c, _, requests, err := ssh.NewServerConn(raw, cfg)
		if err != nil {
			return
		}
		defer c.Close()
		for req := range requests {
			if req.Type != "svnc-confirm@jumpvnc" || !req.WantReply || len(req.Payload) != 0 {
				if err := req.Reply(false, nil); err != nil {
					return
				}
				continue
			}
			if result != "" {
				if err := req.Reply(true, []byte(result)); err != nil {
					return
				}
			}
		}
	}()
	c, err := ssh.Dial("tcp4", ln.Addr().String(), &ssh.ClientConfig{User: "vncuser", HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()), Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestConfirmSVNC(t *testing.T) {
	for _, tt := range []struct {
		version, result string
		want            error
		count           int
	}{
		{"JumpVNC", "", nil, 0},
		{"JumpVNC_confirm_90", "", ConfirmationError("SVNC-5003"), 0},
		{"JumpVNC_confirm_30", "view", nil, 2},
		{"JumpVNC_confirm_30", "control", nil, 2},
		{"JumpVNC_confirm_30", "SVNC-5001", ConfirmationError("SVNC-5001"), 1},
		{"JumpVNC_confirm_30", "SVNC-5002", ConfirmationError("SVNC-5002"), 1},
		{"JumpVNC_confirm_30", "SVNC-5004", ConfirmationError("SVNC-5004"), 1},
		{"JumpVNC_confirm_30", "unexpected", ConfirmationError("SVNC-5003"), 1},
	} {
		t.Run(tt.version+"_"+tt.result, func(t *testing.T) {
			c := confirmationAgent(t, tt.version, tt.result)
			count := 0
			confirmed, view, err := confirmSVNC(context.Background(), c, func(seconds int, view bool) error {
				count++
				if count == 1 && (seconds != 30 || view) || count == 2 && (seconds != 0 || view != (tt.result == "view")) {
					t.Errorf("status %d %v", seconds, view)
				}
				return nil
			})
			if !errors.Is(err, tt.want) || confirmed != (tt.count == 2) || view != (tt.result == "view") || count != tt.count {
				t.Fatalf("got %v,%v,%v (%d events)", confirmed, view, err, count)
			}
		})
	}
	t.Run("cancel", func(t *testing.T) {
		c := confirmationAgent(t, "JumpVNC_confirm_60", "")
		_, _, err := confirmSVNC(context.Background(), c, func(int, bool) error { return context.Canceled })
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}
