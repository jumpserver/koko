package x11

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image/jpeg"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

func TestCaptureRequiresFrame(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := display{ctx: ctx, cancel: cancel}
	f := forwarder{ctx: t.Context(), Options: Options{VideoPath: filepath.Join(t.TempDir(), "video.mp4"), FFmpegPath: "false"}}
	if d.capture(&f, ":0", "") == nil {
		t.Fatal("accepted X11 without any recording frames")
	}
}

// Exercise two real SSH transports, a private client display and the encoded pixels.
func TestRecording(t *testing.T) {
	if os.Getenv("KOKO_TEST_X11") == "" {
		t.Skip("requires Xvfb, Xephyr, twm, xsetroot and ffmpeg with x11grab")
	}
	dir := t.TempDir()
	auth := filepath.Join(dir, "client")
	cookie := make([]byte, 16)
	rand.Read(cookie)
	check(t, writeAuthority(auth, cookie))
	x := exec.CommandContext(t.Context(), "Xvfb", "-displayfd", "1", "-nolisten", "tcp", "-auth", auth, "-screen", "0", "1280x720x24")
	r, err := x.StdoutPipe()
	check(t, err)
	check(t, x.Start())
	defer func() { _ = x.Process.Signal(os.Interrupt); _ = x.Wait() }()
	line, err := bufio.NewReader(r).ReadString('\n')
	check(t, err)
	video := filepath.Join(dir, "session.1.part.mp4")
	req := Request{false, "MIT-MAGIC-COOKIE-1", hex.EncodeToString(cookie), 0}
	asset, forwarded, incoming, stop := x11Pair(t, req, nil, Options{
		VideoPath: video, FFmpegPath: "ffmpeg", OnInput: func(bool) error { return nil },
	})
	go func() {
		if ch := <-incoming; ch != nil {
			conn, _, err := ch.Accept()
			if err == nil {
				client, err := net.Dial("unix", "/tmp/.X11-unix/X"+strings.TrimSpace(line))
				if err == nil {
					bridge(client, conn)
				}
			}
		}
	}()
	drawRed(t, asset, forwarded)
	checkRecording(t, stop, video)
}

func TestWebWatchRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A missing FFmpeg fails immediately without starting a process.
		web := Web{ready: make(chan struct{}), source: watchSource{ctx: t.Context()}}
		close(web.ready)
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 92*time.Second)
		defer cancel()
		var attempts int
		web.Watch(ctx, func([]byte) { attempts++ })
		// Attempts at 0, 1, 3, 7, 15, 31, 61 and 91 seconds.
		if elapsed := time.Since(start); attempts != 8 || elapsed != 92*time.Second {
			t.Fatalf("unexpected capture retries: attempts=%d elapsed=%v", attempts, elapsed)
		}
	})
}

func TestWebDisplay(t *testing.T) {
	if os.Getenv("KOKO_TEST_X11_WEB") == "" {
		t.Skip("requires Xvnc, twm, xsetroot and ffmpeg with x11grab")
	}
	for _, mode := range []string{"null", "recording"} {
		t.Run(mode, func(t *testing.T) {
			video := filepath.Join(t.TempDir(), "session.1.part.mp4")
			ctx, lock := context.WithCancel(t.Context())
			defer lock()
			opts := Options{FFmpegPath: "ffmpeg", OnInput: func(bool) error { return ctx.Err() }}
			if mode == "recording" {
				opts.VideoPath = video
			}
			reader, writer := net.Pipe()
			defer reader.Close()
			defer writer.Close()
			web := &Web{Send: func(data []byte) {
				if len(data) == 0 {
					_ = writer.Close()
					return
				}
				_, _ = writer.Write(data)
			}}
			asset, forwarded, _, stop := x11Pair(t, Request{}, web, opts)
			watch, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			frames := make(chan []byte, 1)
			observe := func() {
				web.Watch(watch, func(frame []byte) {
					select {
					case frames <- frame:
					case <-watch.Done():
					}
				})
				close(frames)
			}
			if mode == "null" {
				go observe() // Subscribe before the first graphical application.
			}
			drawRed(t, asset, forwarded)
			if mode == "recording" {
				go observe() // Join an already active display.
			}
			for frame := range frames {
				img, err := jpeg.Decode(bytes.NewReader(frame))
				check(t, err)
				r, g, _, _ := img.At(20, 20).RGBA()
				if r > 200<<8 && g < 30<<8 {
					break
				}
			}
			check(t, watch.Err())
			_ = reader.SetReadDeadline(time.Now().Add(3 * time.Second))
			read := func(n int) []byte {
				t.Helper()
				data := make([]byte, n)
				_, err := io.ReadFull(reader, data)
				check(t, err)
				return data
			}
			version := read(12)
			if string(version) != "RFB 003.008\n" {
				t.Fatalf("unexpected RFB version %q", version)
			}
			lock() // Pausing input must not interrupt RFB negotiation.
			web.Input(version)
			if !bytes.Equal(read(2), []byte{1, 1}) {
				t.Fatal("expected a private RFB socket with security type None")
			}
			web.Input([]byte{1, 1}) // select None, then ClientInit shared flag
			if binary.BigEndian.Uint32(read(4)) != 0 || binary.BigEndian.Uint16(read(2)) != 1280 || binary.BigEndian.Uint16(read(2)) != 720 {
				t.Fatal("RFB did not initialize the forwarded display")
			}
			if mode == "recording" {
				checkRecording(t, stop, video)
			} else {
				web.Input(nil)
				_, err := io.Copy(io.Discard, reader)
				check(t, err) // server close frame ends the stream
				if _, err := os.Stat(video); !os.IsNotExist(err) {
					t.Fatal("unexpected recording with null storage")
				}
			}
			if frame, ok := <-frames; !ok || frame != nil {
				t.Fatal("observer did not clear the closed display")
			}
		})
	}
}

func bridge(a, b io.ReadWriteCloser) {
	defer a.Close()
	defer b.Close()
	go func() { _, _ = io.Copy(b, a); _ = b.Close() }()
	_, _ = io.Copy(a, b)
}

func drawRed(t *testing.T, asset *gossh.ServerConn, forwarded *Request) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	check(t, err)
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			defer conn.Close()
			ch, _, err := asset.OpenChannel("x11", origin)
			if err == nil {
				bridge(conn, ch)
			}
		}
	}()
	remote, _ := hex.DecodeString(forwarded.AuthCookie)
	auth := filepath.Join(t.TempDir(), "asset")
	check(t, writeAuthority(auth, remote))
	draw := exec.CommandContext(t.Context(), "xsetroot", "-solid", "red")
	draw.Env = []string{fmt.Sprintf("DISPLAY=127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port-6000), "XAUTHORITY=" + auth}
	if out, err := draw.CombinedOutput(); err != nil {
		t.Fatalf("draw on forwarded display: %v %s", err, out)
	}
}

func checkRecording(t *testing.T, stop func(), video string) {
	t.Helper()
	time.Sleep(500 * time.Millisecond)
	stop()
	pixels, err := exec.CommandContext(t.Context(), "ffmpeg", "-loglevel", "error", "-threads", "1", "-filter_threads", "1", "-i", video, "-vf", "scale=1:1", "-pix_fmt", "rgb24", "-threads", "1", "-f", "rawvideo", "-").Output()
	if err != nil || len(pixels) < 6 || pixels[len(pixels)-3] < 200 || pixels[len(pixels)-2] > 30 {
		t.Fatalf("missing red frame: %x, %v", pixels, err)
	}
}
