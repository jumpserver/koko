package x11

import (
	"context"
	"encoding/hex"
	"sync/atomic"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
)

const authProtocol = "MIT-MAGIC-COOKIE-1"

// Request is the x11-req payload from RFC 4254 section 6.3.1.
type Request struct {
	SingleConnection bool
	AuthProtocol     string
	AuthCookie       string
	ScreenNumber     uint32
}

type contextKey struct{}

type forwarding struct {
	Request
	used atomic.Bool
	web  *Web
}

func FromContext(ctx context.Context) *Request {
	f, _ := ctx.Value(contextKey{}).(*forwarding)
	if f == nil {
		return nil
	}
	return &f.Request
}

// allowConnection shares a single-connection limit across all assets opened
// from the same SSH session, including concurrent terminal tabs.
func allowConnection(ctx context.Context) bool {
	f, _ := ctx.Value(contextKey{}).(*forwarding)
	return f != nil && (!f.SingleConnection || f.used.CompareAndSwap(false, true))
}

// gliderlabs shares its context across channels on the SSH transport. Keep
// the X11 request local to the channel that negotiated it.
type sessionChannel struct {
	ssh.Context
	gossh.NewChannel
	ctx context.Context
}

func SessionHandler(srv *ssh.Server, conn *gossh.ServerConn, ch gossh.NewChannel, ctx ssh.Context) {
	session := &sessionChannel{Context: ctx, NewChannel: ch, ctx: ctx}
	ssh.DefaultSessionHandler(srv, conn, session, session)
}

// Plain channels retain the SSH transport lifetime. A negotiated X11
// channel owns a child context until its own request stream closes.
func (s *sessionChannel) Done() <-chan struct{} { return s.ctx.Done() }
func (s *sessionChannel) Err() error            { return s.ctx.Err() }
func (s *sessionChannel) Value(key any) any     { return s.ctx.Value(key) }

func (s *sessionChannel) Accept() (gossh.Channel, <-chan *gossh.Request, error) {
	ch, requests, err := s.NewChannel.Accept()
	if err != nil {
		return nil, nil, err
	}
	out := make(chan *gossh.Request)
	go func() {
		defer close(out)
		started := false
		for req := range requests {
			next := req
			switch req.Type {
			case "shell", "exec", "subsystem":
				started = true
			case "x11-req":
				// A no-reply placeholder on this unbuffered channel makes the
				// handler finish earlier requests before we send our reply.
				next = &gossh.Request{Type: req.Type}
			}
			select {
			case out <- next:
			case <-s.Done():
				return
			}
			if req.Type == "x11-req" {
				var payload Request
				ok := !started && FromContext(s.ctx) == nil && payload.parse(req.Payload)
				if ok {
					// The unbuffered stream publishes ctx before shell/exec starts.
					ctx, cancel := context.WithCancel(s.Context)
					defer cancel()
					s.ctx = context.WithValue(ctx, contextKey{}, &forwarding{Request: payload})
				}
				_ = req.Reply(ok, nil)
			}
		}
	}()
	return ch, out, nil
}

func (r *Request) parse(payload []byte) bool {
	if len(payload) > 128 || gossh.Unmarshal(payload, r) != nil ||
		r.AuthProtocol != authProtocol || len(r.AuthCookie) != 32 || r.ScreenNumber > 255 {
		return false
	}
	_, err := hex.DecodeString(r.AuthCookie)
	return err == nil
}
