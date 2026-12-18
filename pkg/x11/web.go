package x11

import (
	"context"
	"net"
	"sync/atomic"
	"time"
)

// Web binds a private Xvnc connection to the owner's terminal WebSocket.
// It never listens on a network port or shares the terminal's byte stream.
type Web struct {
	Send func([]byte)

	client atomic.Pointer[webClient]
}

type webClient struct {
	net.Conn
	input func(bool) error
}

func WithWeb(ctx context.Context, w *Web) context.Context {
	return context.WithValue(ctx, contextKey{}, &forwarding{
		Request: Request{AuthProtocol: authProtocol}, web: w,
	})
}

// Input is called serially by the WebSocket reader. Never block other
// terminals on the socket indefinitely if the X server stops responding.
func (w *Web) Input(data []byte) {
	conn := w.client.Load()
	if conn == nil || len(data) > 64<<10 {
		return
	}
	switch {
	case len(data) == 0: // viewer failed, keep the terminal open
		_ = conn.Close()
		return
	case data[0] == 4 || data[0] == 5 || data[0] == 255:
		// Gate keys and pointer events, never the handshake or repaints.
		if conn.input != nil && conn.input(true) != nil {
			return
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write(data); err != nil {
		_ = conn.Close()
	}
}

func (w *Web) serve(d *display, conn net.Conn, input func(bool) error) {
	stop := context.AfterFunc(d.ctx, func() { _ = conn.Close() })
	defer stop()
	defer conn.Close()
	w.client.Store(&webClient{conn, input})
	defer w.Send(nil)
	defer d.close()
	defer w.client.Store(nil)
	buf := make([]byte, 32<<10)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			w.Send(append([]byte(nil), buf[:n]...))
		}
		if err != nil {
			return
		}
	}
}
