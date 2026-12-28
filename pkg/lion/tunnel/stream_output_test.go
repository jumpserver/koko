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

func startTestGuacdSink(t *testing.T) *guacd.Tunnel {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen test guacd: %v", err)
	}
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
					if _, readErr := dec.ReadInstruction(); readErr != nil {
						return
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
	return tun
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

func newTestOutputStreamFilter(t *testing.T) (*OutputStreamInterceptingFilter, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.GetConf()
	cfg.FTPFilePath = dir
	orig := config.GlobalConfig
	config.GlobalConfig = &cfg
	t.Cleanup(func() { config.GlobalConfig = orig })

	tun := startTestGuacdSink(t)
	conn := &Connection{guacdTunnel: tun}
	return &OutputStreamInterceptingFilter{
		acknowledgeBlobs: true,
		tunnel:           conn,
		streams:          map[string]*OutStreamResource{},
	}, dir
}

func TestOutputStreamInterceptingFilterWritesAndCloses(t *testing.T) {
	filter, dir := newTestOutputStreamFilter(t)

	recorder := proxy.NewFTPFileRecord(nil, &testOutputStreamStorage{}, 1024*1024)
	ftpLog := &model.FTPLog{
		ID:        "stream-download-ok",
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

	blob := guacd.NewInstruction(guacd.InstructionStreamingBlob, "7", base64.StdEncoding.EncodeToString([]byte("hello-file")))
	if got := filter.Filter(&blob); got != nil {
		t.Fatalf("expected intercepted blob to return nil, got %v", got)
	}
	end := guacd.NewInstruction(guacd.InstructionStreamingEnd, "7")
	filter.Filter(&end)

	if err := out.Wait(); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if resp.Body.String() != "hello-file" {
		t.Fatalf("response body = %q, want %q", resp.Body.String(), "hello-file")
	}

	recorder.RemoveFtpLog(ftpLog.ID)
	recordedPath := filepath.Join(dir, ftpLog.DateStart.UTC().Format("2006-01-02"), ftpLog.ID)
	if _, err := os.Stat(recordedPath); !os.IsNotExist(err) {
		t.Fatalf("expected recorded temp file to be cleaned up, stat err = %v", err)
	}
}

func TestOutputStreamInterceptingFilterWriteErrorAndConcurrentClose(t *testing.T) {
	filter, _ := newTestOutputStreamFilter(t)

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

	// 2) Concurrent blob filtering and closeInterceptedStream must be race-free and never double-close.
	ctx, cancel := context.WithCancel(context.Background())
	recorder := proxy.NewFTPFileRecord(nil, &testOutputStreamStorage{}, 1024*1024)
	ftpLog := &model.FTPLog{ID: "stream-concurrent-close", DateStart: common.NewUTCTime(time.Now())}
	outCancel := &OutStreamResource{
		streamIndex: "11",
		writer:      httptest.NewRecorder(),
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
	filter.closeInterceptedStream("11")
	filter.closeInterceptedStream("11")
	wg.Wait()
	recorder.RemoveFtpLog(ftpLog.ID)
}
