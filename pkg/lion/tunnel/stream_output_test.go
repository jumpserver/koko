package tunnel

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/lion/guacd"
	"github.com/jumpserver/koko/pkg/lion/proxy"
	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
)

type testOutputStreamStorage struct {
	uploads chan string
}

func (s *testOutputStreamStorage) TypeName() string { return "s3" }

func (s *testOutputStreamStorage) Upload(filePath, _ string) error {
	if s.uploads != nil {
		s.uploads <- filePath
	}
	return nil
}

func startTestGuacdSink(t *testing.T) (*guacd.Tunnel, <-chan guacd.Instruction) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen test guacd: %v", err)
	}
	received := make(chan guacd.Instruction, 64)
	var (
		wg      sync.WaitGroup
		connsMu sync.Mutex
		conns   = make(map[net.Conn]struct{})
		closed  bool
	)
	t.Cleanup(func() {
		_ = ln.Close()
		connsMu.Lock()
		closed = true
		for c := range conns {
			_ = c.Close()
		}
		connsMu.Unlock()
		wg.Wait()
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			connsMu.Lock()
			if closed {
				connsMu.Unlock()
				_ = c.Close()
				return
			}
			conns[c] = struct{}{}
			connsMu.Unlock()

			wg.Add(1)
			go func(conn net.Conn) {
				defer func() {
					connsMu.Lock()
					delete(conns, conn)
					connsMu.Unlock()
					_ = conn.Close()
					wg.Done()
				}()
				rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
				dec := guacd.NewInstructionDecoder(rw.Reader)
				if _, readErr := dec.ReadInstruction(); readErr != nil {
					return
				}
				argsInst := guacd.NewInstruction("args")
				if _, writeErr := rw.WriteString(argsInst.String()); writeErr != nil {
					return
				}
				if flushErr := rw.Flush(); flushErr != nil {
					return
				}
				for range 6 {
					if _, readErr := dec.ReadInstruction(); readErr != nil {
						return
					}
				}
				readyInst := guacd.NewInstruction("ready", "conn-stream-test")
				if _, writeErr := rw.WriteString(readyInst.String()); writeErr != nil {
					return
				}
				if flushErr := rw.Flush(); flushErr != nil {
					return
				}
				for {
					inst, readErr := dec.ReadInstruction()
					if readErr != nil {
						return
					}
					select {
					case received <- inst:
					default:
					}
				}
			}(c)
		}
	}()

	tun, err := guacd.NewTunnel(ln.Addr().String(), guacd.NewConfiguration(), guacd.NewClientInformation())
	if err != nil {
		t.Fatalf("NewTunnel() error = %v", err)
	}
	t.Cleanup(func() { _ = tun.Close() })
	return tun, received
}

type failingResponseWriter struct {
	header http.Header
	err    error
}

func (f *failingResponseWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *failingResponseWriter) WriteHeader(int) {}

func (f *failingResponseWriter) Write([]byte) (int, error) {
	return 0, f.err
}

func newTestOutputStreamFilter(t *testing.T) (*OutputStreamInterceptingFilter, string, <-chan guacd.Instruction) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.GetConf()
	cfg.FTPFilePath = dir
	orig := config.GlobalConfig
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = orig })

	tun, received := startTestGuacdSink(t)
	conn := &Connection{guacdTunnel: tun}
	return &OutputStreamInterceptingFilter{
		acknowledgeBlobs: true,
		tunnel:           conn,
		streams:          map[string]*OutStreamResource{},
	}, dir, received
}

func waitForGuacdAckCode(t *testing.T, received <-chan guacd.Instruction, streamIndex, wantCode string) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case inst := <-received:
			if inst.Opcode == guacd.InstructionStreamingAck &&
				len(inst.Args) >= 3 &&
				inst.Args[0] == streamIndex &&
				inst.Args[2] == wantCode {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for ack index=%s code=%s", streamIndex, wantCode)
		}
	}
}

func TestOutputStreamInterceptingFilterWritesAndCloses(t *testing.T) {
	filter, dir, _ := newTestOutputStreamFilter(t)

	recorder := proxy.NewFTPFileRecord(nil, &testOutputStreamStorage{}, 1024*1024)
	const fileID = "stream-download-ok"
	ftpLog := &model.FTPLog{
		ID:        fileID,
		DateStart: common.NewUTCTime(time.Now()),
	}
	resp := httptest.NewRecorder()
	out := &OutStreamResource{
		streamIndex: "7",
		writer:      resp,
		ctx:         context.Background(),
		done:        make(chan struct{}),
		ftpLog:      ftpLog,
		recorder:    recorder,
	}

	filter.addOutStream(out)

	const payload = "hello-file"
	blob := guacd.NewInstruction(guacd.InstructionStreamingBlob, "7", base64.StdEncoding.EncodeToString([]byte(payload)))
	if got := filter.Filter(&blob); got != nil {
		t.Fatalf("expected intercepted blob to return nil, got %v", got)
	}
	end := guacd.NewInstruction(guacd.InstructionStreamingEnd, "7")
	filter.Filter(&end)

	if err := out.Wait(); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if resp.Body.String() != payload {
		t.Fatalf("response body = %q, want %q", resp.Body.String(), payload)
	}

	dateDir := filepath.Join(dir, ftpLog.DateStart.UTC().Format("2006-01-02"))
	root, err := os.OpenRoot(dateDir)
	if err != nil {
		t.Fatalf("open recorded date dir: %v", err)
	}
	defer root.Close()
	recorded, err := root.ReadFile(fileID)
	if err != nil {
		t.Fatalf("read recorded FTP file before cleanup: %v", err)
	}
	if string(recorded) != payload {
		t.Fatalf("recorded FTP file = %q, want %q", string(recorded), payload)
	}

	recorder.RemoveFtpLog(ftpLog.ID)
	if _, err := root.Stat(fileID); !os.IsNotExist(err) {
		t.Fatalf("expected recorded temp file to be cleaned up, stat err = %v", err)
	}
}

func TestOutputStreamInterceptingFilterErrorsAndAbort(t *testing.T) {
	filter, _, received := newTestOutputStreamFilter(t)

	// 1) Writer failure closes the stream and propagates the error via Wait().
	writeErr := errors.New("client disconnected")
	outErr := &OutStreamResource{
		streamIndex: "9",
		writer:      &failingResponseWriter{err: writeErr},
		ctx:         context.Background(),
		done:        make(chan struct{}),
		ftpLog:      &model.FTPLog{ID: "stream-write-err", DateStart: common.NewUTCTime(time.Now())},
		recorder:    proxy.NewFTPFileRecord(nil, &testOutputStreamStorage{}, 1024*1024),
	}
	filter.addOutStream(outErr)
	blob := guacd.NewInstruction(guacd.InstructionStreamingBlob, "9", base64.StdEncoding.EncodeToString([]byte("chunk")))
	filter.Filter(&blob)
	if err := outErr.Wait(); !errors.Is(err, writeErr) {
		t.Fatalf("Wait() error = %v, want %v", err, writeErr)
	}
	waitForGuacdAckCode(t, received, "9", strconv.Itoa(guacd.StatusServerError.GuaCode))

	// 2) Client cancellation + abortInterceptedStream closes stream, sends ResourceClosed ack,
	//    and synchronizes with concurrent Filter(blob) so post-abort ResponseWriter writes are race-free.
	ctx, cancel := context.WithCancel(context.Background())
	recorder := proxy.NewFTPFileRecord(nil, &testOutputStreamStorage{}, 1024*1024)
	ftpLog := &model.FTPLog{ID: "stream-concurrent-close", DateStart: common.NewUTCTime(time.Now())}
	resp := httptest.NewRecorder()
	outCancel := &OutStreamResource{
		streamIndex: "11",
		writer:      resp,
		ctx:         ctx,
		done:        make(chan struct{}),
		ftpLog:      ftpLog,
		recorder:    recorder,
	}
	filter.addOutStream(outCancel)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 20 {
			b := guacd.NewInstruction(guacd.InstructionStreamingBlob, "11", base64.StdEncoding.EncodeToString([]byte("part")))
			filter.Filter(&b)
		}
	}()
	cancel()
	if err := outCancel.Wait(); err == nil {
		t.Fatal("expected Wait() to return cancellation error")
	}
	filter.abortInterceptedStream("11")
	filter.abortInterceptedStream("11")
	// Simulate server.go writing the HTTP error response after abortInterceptedStream returns.
	_, _ = resp.Write([]byte("error-response"))
	wg.Wait()
	waitForGuacdAckCode(t, received, "11", strconv.Itoa(guacd.StatusResourceClosed.GuaCode))
	recorder.RemoveFtpLog(ftpLog.ID)

	// 3) addOutStream propagates sendAck failure via out.Wait().
	_ = filter.tunnel.guacdTunnel.Close()
	outClosedTunnel := &OutStreamResource{
		streamIndex: "12",
		writer:      httptest.NewRecorder(),
		ctx:         context.Background(),
		done:        make(chan struct{}),
		ftpLog:      &model.FTPLog{ID: "stream-closed-tunnel", DateStart: common.NewUTCTime(time.Now())},
		recorder:    recorder,
	}
	filter.addOutStream(outClosedTunnel)
	if err := outClosedTunnel.Wait(); err == nil {
		t.Fatal("expected Wait() to return sendAck error when guacd tunnel is closed")
	}
}
