package x11

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"

	"github.com/jumpserver/koko/pkg/logger"
)

type Options struct {
	VideoPath  string
	FFmpegPath string
	OnInput    func(active bool) error
}

type forwarder struct {
	Options
	ctx    context.Context
	parent *gossh.ServerConn
	web    *Web
	cookie []byte
	remote []byte

	mu      sync.Mutex
	display *display
}

// Forward must run before shell/exec on a dedicated asset connection.
// SSH reverse channels identify the connection, not the originating session.
func Forward(ctx context.Context, client *gossh.Client, session *gossh.Session, opts Options) (func(), error) {
	request, _ := ctx.Value(contextKey{}).(*forwarding)
	parent, _ := ctx.Value(ssh.ContextKeyConn).(*gossh.ServerConn)
	if request == nil || (parent == nil && request.web == nil) {
		return nil, errors.New("missing X11 session")
	}
	// Keep the SSH client's cookie on the client side of the proxy.
	cookie, _ := hex.DecodeString(request.AuthCookie)
	remote := make([]byte, 16)
	rand.Read(remote)
	payload := request.Request
	payload.AuthCookie = hex.EncodeToString(remote)
	if opts.VideoPath != "" {
		payload.ScreenNumber = 0 // the nested display has one screen
	}
	// Luna requests X11 automatically. Send it before the PTY without waiting
	// for an acknowledgement from assets that ignore X11. Native -X/-Y
	// requests still need a reply so we can report an explicit refusal.
	wantReply := request.web == nil
	if wantReply {
		timeout := time.AfterFunc(15*time.Second, func() { _ = client.Close() })
		defer timeout.Stop()
	}
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	ok, err := session.SendRequest("x11-req", wantReply, gossh.Marshal(payload))
	stop()
	if err != nil {
		return nil, err
	}
	if wantReply && !ok {
		return nil, errors.New("asset refused X11 forwarding")
	}
	incoming := client.HandleChannelOpen("x11")
	if incoming == nil {
		return nil, errors.New("X11 channel handler already registered")
	}
	ctx, cancel := context.WithCancel(ctx)
	f := &forwarder{Options: opts, ctx: ctx, parent: parent, web: request.web, cookie: cookie, remote: remote}
	go f.serve(incoming)
	finish := sync.OnceFunc(func() {
		// Give FFmpeg time to finish while the parent display is still open.
		// If a display is starting, cancel the pending handshake first.
		if !f.mu.TryLock() {
			cancel()
			f.mu.Lock()
		}
		defer f.mu.Unlock()
		defer cancel()
		if f.display != nil {
			f.display.close()
		}
	})
	context.AfterFunc(ctx, finish)
	return finish, nil
}

// Bound handshakes and active channels, including SSH channel opens that
// the requesting client never answers.
var channelSlots = make(chan struct{}, 256)

func (f *forwarder) serve(incoming <-chan gossh.NewChannel) {
	slots := make(chan struct{}, 16)
	// Drain the handler until the dedicated SSH transport closes. The SSH
	// client cannot unregister a handler and blocks if its queue fills up.
	for ch := range incoming {
		var origin struct {
			Address string
			Port    uint32
		}
		if f.ctx.Err() != nil || len(ch.ExtraData()) > 128 || gossh.Unmarshal(ch.ExtraData(), &origin) != nil ||
			net.ParseIP(origin.Address) == nil || origin.Port > 65535 ||
			len(slots) == cap(slots) || !allowConnection(f.ctx) {
			_ = ch.Reject(gossh.Prohibited, "X11 connection denied")
			continue
		}
		select {
		case channelSlots <- struct{}{}:
			slots <- struct{}{}
			go func() {
				defer func() { <-slots; <-channelSlots }()
				if err := f.forward(ch); err != nil && f.ctx.Err() == nil {
					logger.Warnf("X11 forwarding failed: %v", err)
				}
			}()
		default:
			_ = ch.Reject(gossh.ResourceShortage, "X11 connection limit reached")
		}
	}
}

func (f *forwarder) forward(ch gossh.NewChannel) error {
	asset, requests, err := ch.Accept()
	if err != nil {
		return err
	}
	defer asset.Close()
	go gossh.DiscardRequests(requests)
	timer := time.AfterFunc(10*time.Second, func() { _ = asset.Close() })
	setup, err := readSetup(asset, f.remote)
	timer.Stop()
	if err != nil {
		return err
	}
	if f.OnInput != nil {
		if err := f.OnInput(false); err != nil {
			return err
		}
	}
	if f.VideoPath == "" && f.web == nil {
		return f.toClient(asset, setup, ch.ExtraData())
	}
	nested, err := f.getDisplay(ch.ExtraData())
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", nested.socket, 3*time.Second)
	if err != nil {
		return err
	}
	copy(setup[32:], nested.cookie)
	// RFB frames may contain multiple messages. Apply the session guard
	// again at X11 event boundaries before any input reaches the asset.
	return f.relay(asset, conn, setup, f.web != nil)
}

func (f *forwarder) toClient(src io.ReadWriteCloser, setup, origin []byte) error {
	if err := f.ctx.Err(); err != nil {
		return err
	}
	client, requests, err := f.parent.OpenChannel("x11", origin)
	if err != nil {
		return err
	}
	go gossh.DiscardRequests(requests)
	copy(setup[32:], f.cookie)
	return f.relay(src, client, setup, true)
}

func (f *forwarder) relay(src, dst io.ReadWriteCloser, setup []byte, filterInput bool) error {
	closeBoth := sync.OnceFunc(func() {
		_ = src.Close()
		_ = dst.Close()
	})
	stop := context.AfterFunc(f.ctx, closeBoth)
	defer stop()
	defer closeBoth()
	if err := f.ctx.Err(); err != nil {
		return err
	}
	if _, err := dst.Write(setup); err != nil {
		return err
	}
	go func() {
		defer closeBoth()
		_, _ = io.Copy(dst, src)
	}()
	if filterInput && f.OnInput != nil {
		copyClientEvents(src, dst, setup[0], f.OnInput)
	} else {
		_, _ = io.Copy(src, dst)
	}
	return nil
}

// Read the X server's setup reply followed by complete replies and events.
// Screen repaints must not refresh the idle timer. While the session is
// locked, discard input events without breaking the X connection or queuing
// keystrokes for delivery when it is unlocked.
func copyClientEvents(dst io.Writer, src io.Reader, endian byte, input func(bool) error) {
	var order binary.ByteOrder = binary.LittleEndian
	if endian == 'B' {
		order = binary.BigEndian
	}
	r := bufio.NewReaderSize(src, 32<<10)
	head, err := r.Peek(8)
	if err != nil {
		return
	}
	if _, err = io.CopyN(dst, r, 8+4*int64(order.Uint16(head[6:]))); err != nil {
		return
	}
	for {
		head, err = r.Peek(32)
		if err != nil {
			return
		}
		kind := head[0] & 0x7f
		size := int64(32)
		if kind == 1 || kind == 35 { // reply or GenericEvent
			size += 4 * int64(order.Uint32(head[4:]))
		}
		out := dst
		if kind >= 2 {
			event := uint16(kind)
			if kind == 35 { // XInput2 event type
				event = order.Uint16(head[8:])
			}
			if input(event >= 2 && event <= 6) != nil {
				out = io.Discard
			}
		}
		if _, err := io.CopyN(out, r, size); err != nil {
			return
		}
	}
}

// MIT-MAGIC-COOKIE-1 setup contains a fixed-size header, padded authentication
// name and 16-byte cookie, in the X client's byte order.
func readSetup(r io.Reader, cookie []byte) ([]byte, error) {
	var setup [48]byte
	if _, err := io.ReadFull(r, setup[:12]); err != nil {
		return nil, err
	}
	var order binary.ByteOrder
	switch setup[0] {
	case 'l':
		order = binary.LittleEndian
	case 'B':
		order = binary.BigEndian
	default:
		return nil, errors.New("invalid X11 byte order")
	}
	if order.Uint16(setup[2:]) != 11 || order.Uint16(setup[6:]) != 18 || order.Uint16(setup[8:]) != 16 {
		return nil, errors.New("invalid X11 setup")
	}
	if _, err := io.ReadFull(r, setup[12:]); err != nil {
		return nil, err
	}
	if string(setup[12:30]) != authProtocol || subtle.ConstantTimeCompare(setup[32:], cookie) != 1 {
		return nil, errors.New("invalid X11 authentication")
	}
	return setup[:], nil
}
