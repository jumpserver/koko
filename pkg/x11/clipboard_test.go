package x11

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

func TestWebClipboard(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	paused := true
	web := Web{Clipboard: Clipboard{Copy: true, Paste: true, PasteLimit: 3}}
	ctx := WithWeb(t.Context(), &web)
	web.client.Store(&webClient{Conn: client, input: func(bool) error {
		if paused {
			return context.Canceled
		}
		return nil
	}})
	// RFB Extended Clipboard, UTF-8 Provide. noVNC flushes the zlib stream
	// without a final checksum and may split it across WebSocket messages.
	var payload bytes.Buffer
	w := zlib.NewWriter(&payload)
	text := []byte("中\r\n🙂\x00")
	check(t, binary.Write(w, binary.BigEndian, uint32(len(text))))
	_, err := w.Write(text)
	check(t, err)
	check(t, w.Flush())
	provide := append([]byte{6, 0, 0, 0, 0, 0, 0, 0, 16, 0, 0, 1}, payload.Bytes()...)
	binary.BigEndian.PutUint32(provide[4:], uint32(8-len(provide)))
	check(t, w.Close())
	caps := []byte{6, 0, 0, 0, 255, 255, 255, 248, 31, 0, 0, 1, 0, 0, 0, 0}
	notify := []byte{6, 0, 0, 0, 255, 255, 255, 252, 8, 0, 0, 1}
	cancel := []byte{6, 0, 0, 0, 255, 255, 255, 252, 8, 0, 0, 0}
	legacy := []byte{6, 0, 0, 0, 0, 0, 0, 1, 'x'}
	repaint := []byte{3, 0, 0, 0, 0, 0, 0, 1, 0, 1}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer client.Close()
		web.Input(caps)
		web.Input(append(repaint, legacy...))
		web.Input(repaint)
		web.Input(notify)
		web.Input(provide)
		web.Input(legacy)
		// Even a partial header received while paused invalidates that paste.
		web.Input(legacy[:4])
		paused = false
		web.Input(legacy[4:])
		// A pause in the middle must not be forgotten when the last chunk arrives.
		web.Input(notify)
		web.Input(provide[:12])
		paused = true
		web.Input(provide[12:16])
		paused = false
		web.Input(provide[16:])
		// Pause and resume may both happen without receiving any input.
		web.Input(notify)
		web.Input(provide[:12])
		InterruptPaste(ctx)
		web.Input(provide[12:])
		// Xvnc requested text, but the entire response arrived after resume.
		web.Input(notify)
		InterruptPaste(ctx)
		web.Input(repaint) // Cancellation must precede further viewer traffic.
		web.Input(provide)
		web.Clipboard.PasteLimit = 2
		web.Input(notify)
		web.Input(provide)
		web.Clipboard.PasteLimit = 3
		web.Input(notify)
		web.Input(repaint)
		web.Input(provide[:11])
		web.Input(provide[11:])
		InterruptPaste(ctx) // No outstanding request after a successful paste.
		web.Clipboard.Paste = false
		web.Input(legacy)
		web.Input(notify)
		web.Input(provide)
	}()
	check(t, server.SetReadDeadline(time.Now().Add(3*time.Second)))
	var got bytes.Buffer
	_, err = got.ReadFrom(server)
	check(t, err)
	<-done
	want := bytes.Join([][]byte{
		caps, repaint,
		notify, cancel, notify, cancel, // Interrupted fragments.
		notify, cancel, repaint, // Interrupted before Provide.
		notify, cancel, // Over the text limit.
		notify, repaint, provide,
	}, nil)
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatal("expected cancellation of interrupted and rejected transfers, then one valid paste")
	}
}
