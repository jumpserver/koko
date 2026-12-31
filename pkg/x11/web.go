package x11

import (
	"context"
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Web binds a private Xvnc connection to the owner's terminal WebSocket.
// It never listens on a network port or shares the terminal's byte stream.
type Web struct {
	Send      func([]byte)
	Clipboard Clipboard

	client atomic.Pointer[webClient]
	ready  chan struct{}
	source watchSource // Published once, when ready closes.
}

type webClient struct {
	net.Conn
	input func(bool) error

	mu             sync.Mutex // Serialize viewer input and clipboard cancellation writes.
	handshake      int
	cutText        []byte
	discardCutText bool
	pastePending   bool // A text Notify was forwarded, but not its Provide.
}

// The version banner is followed by the security selection and ClientInit.
const rfbVersion = "RFB 003.008\n"
const handshakeSize = len(rfbVersion) + 2

// noVNC flushes each RFB message separately except for large clipboard
// transfers. Check boundaries so a paste cannot ride behind a repaint.
func validViewerMessage(data []byte) bool {
	switch data[0] {
	case 0: // SetPixelFormat
		return len(data) == 20
	case 2: // SetEncodings
		return len(data) >= 4 && len(data) == 4+4*int(binary.BigEndian.Uint16(data[2:]))
	case 3, 150: // FramebufferUpdateRequest, EnableContinuousUpdates
		return len(data) == 10
	case 4: // KeyEvent
		return len(data) == 8
	case 5: // PointerEvent, with optional extended buttons
		return len(data) == 6 && data[1]&0x80 == 0 || len(data) == 7 && data[1]&0x80 != 0
	case 248: // ClientFence
		return len(data) >= 9 && len(data) == 9+int(data[8])
	case 250: // XVP
		return len(data) == 4
	case 251: // SetDesktopSize (disabled in Xvnc)
		return len(data) >= 8 && len(data) == 8+16*int(data[6])
	case 255: // QEMU extended key
		return len(data) == 12 && data[1] == 0
	default:
		return false
	}
}

func WithWeb(ctx context.Context, w *Web) context.Context {
	w.ready = make(chan struct{})
	return context.WithValue(ctx, contextKey{}, &forwarding{
		Request: Request{AuthProtocol: authProtocol}, web: w,
	})
}

func WebFromContext(ctx context.Context) *Web {
	if ctx == nil {
		return nil
	}
	f, _ := ctx.Value(contextKey{}).(*forwarding)
	if f == nil {
		return nil
	}
	return f.web
}

// InterruptPaste cancels the selection even between Notify and Provide.
// Still consume any remaining fragments to preserve RFB framing.
func InterruptPaste(ctx context.Context) {
	if w := WebFromContext(ctx); w != nil {
		if c := w.client.Load(); c != nil {
			c.mu.Lock()
			c.discardCutText = c.cutText != nil
			c.cancelPaste()
			c.mu.Unlock()
		}
	}
}

// Input is called serially by the WebSocket reader. Never block other
// terminals on the socket indefinitely if the X server stops responding.
func (w *Web) Input(data []byte) {
	conn := w.client.Load()
	if conn == nil || len(data) > 64<<10 {
		return
	}
	conn.mu.Lock()
	defer conn.mu.Unlock()
	switch {
	case len(data) == 0: // viewer failed, keep the terminal open
		_ = conn.Close()
		return
	case conn.handshake > 0:
		// Private Xvnc always uses RFB 3.8 with security type None.
		if len(data) > conn.handshake || (conn.handshake == handshakeSize && string(data) != rfbVersion) {
			_ = conn.Close()
			return
		}
		conn.handshake -= len(data)
	case conn.cutText != nil || data[0] == 6:
		// noVNC flushes large ClientCutText messages in 10 KiB chunks.
		// Never forward a partial paste or mistake its bytes for input.
		data = conn.clipboardMessage(data)
		if data == nil {
			if conn.input != nil && conn.input(false) != nil {
				conn.discardCutText = true
			}
			return
		}
		conn.sendClipboard(data, w.Clipboard)
		conn.discardCutText = false
		return
	case !validViewerMessage(data):
		return
	case data[0] == 4 || data[0] == 5 || data[0] == 255:
		if conn.input != nil && conn.input(true) != nil {
			return
		}
	}
	conn.writeMessage(data)
}

func (c *webClient) writeMessage(data []byte) {
	_ = c.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := c.Write(data); err != nil {
		_ = c.Close()
	}
}

func (w *Web) serve(d *display, conn net.Conn, input func(bool) error) {
	stop := context.AfterFunc(d.ctx, func() { _ = conn.Close() })
	defer stop()
	defer conn.Close()
	w.client.Store(&webClient{Conn: conn, input: input, handshake: handshakeSize})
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
