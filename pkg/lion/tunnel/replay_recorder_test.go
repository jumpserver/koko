package tunnel

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sshutil "github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/lion/guacd"
	"github.com/jumpserver/koko/pkg/lion/session"
	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/koko/sdk-go/service/videoworker"
)

type mockGuacdHandler func(connIndex int, conn net.Conn, rw *bufio.ReadWriter, dec *guacd.InstructionDecoder)

func startMockGuacdServer(t *testing.T, onHandshake func(connIndex int), handler mockGuacdHandler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock guacd: %v", err)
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

	var connCount atomic.Int32
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			connsMu.Lock()
			if closed {
				connsMu.Unlock()
				_ = conn.Close()
				return
			}
			conns[conn] = struct{}{}
			connsMu.Unlock()

			idx := int(connCount.Add(1)) - 1
			wg.Add(1)
			go func(c net.Conn, n int) {
				defer func() {
					connsMu.Lock()
					delete(conns, c)
					connsMu.Unlock()
					_ = c.Close()
					wg.Done()
				}()
				rw := bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c))
				dec := guacd.NewInstructionDecoder(rw.Reader)
				if err := performMockGuacdHandshake(rw, dec, func() {
					if onHandshake != nil {
						onHandshake(n)
					}
				}); err != nil {
					return
				}
				handler(n, c, rw, dec)
			}(conn, idx)
		}
	}()
	return ln.Addr().String()
}

func performMockGuacdHandshake(rw *bufio.ReadWriter, dec *guacd.InstructionDecoder, beforeReady func()) error {
	// Read "select"
	if _, err := dec.ReadInstruction(); err != nil {
		return err
	}
	if err := writeGuacInstruction(rw, "args"); err != nil {
		return err
	}
	// Read size, audio, video, image, timezone, connect
	for i := 0; i < 6; i++ {
		if _, err := dec.ReadInstruction(); err != nil {
			return err
		}
	}
	if beforeReady != nil {
		beforeReady()
	}
	return writeGuacInstruction(rw, "ready", "conn-1")
}

func writeGuacInstruction(rw *bufio.ReadWriter, opcode string, args ...string) error {
	inst := guacd.NewInstruction(opcode, args...)
	if _, err := rw.WriteString(inst.String()); err != nil {
		return err
	}
	return rw.Flush()
}

func formatGuacInstructions(insts ...guacd.Instruction) string {
	var b strings.Builder
	for i := range insts {
		b.WriteString(insts[i].String())
	}
	return b.String()
}

func serveRotatingPart0(rw *bufio.ReadWriter, dec *guacd.InstructionDecoder, payload string) {
	_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "1000")
	_, _ = dec.ReadInstruction() // sync echo
	_ = writeGuacInstruction(rw, "blob", "0", payload)
	_, _ = dec.ReadInstruction() // disconnect triggered by exceeding MaxSize
	_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "2000")
	_, _ = dec.ReadInstruction() // sync echo
	_ = writeGuacInstruction(rw, guacd.InstructionClientDisconnect)
}

func waitChannel(t *testing.T, ch <-chan struct{}, timeout time.Duration, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func setTestSessionFolderPath(t *testing.T, dir string) {
	t.Helper()
	orig := config.GlobalConfig
	cfg := config.GetConf()
	cfg.SessionFolderPath = dir
	cfg.EnableVideoWorker = false
	config.GlobalConfig = &cfg
	t.Cleanup(func() {
		config.GlobalConfig = orig
	})
}

type mockReplayUploadServer struct {
	failConfirmation atomic.Bool
	confirmed        atomic.Bool
	apiClient        *service.JMService
	mu               sync.Mutex
	uploadedFiles    map[string][]byte
	uploadSuccess    chan struct{}
	once             sync.Once
}

func startMockReplayUploadServer(t *testing.T) *mockReplayUploadServer {
	t.Helper()
	mock := &mockReplayUploadServer{
		uploadedFiles: make(map[string][]byte),
		uploadSuccess: make(chan struct{}),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && mock.failConfirmation.Load():
			http.Error(w, "not confirmed", http.StatusServiceUnavailable)
			return
		case r.Method == http.MethodPatch:
			mock.confirmed.Store(true)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/replay/"):
			file, header, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			defer file.Close()
			data, err := io.ReadAll(file)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			mock.mu.Lock()
			mock.uploadedFiles[header.Filename] = data
			mock.mu.Unlock()
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "lifecycle"):
			var payload struct {
				Event string `json:"event"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err == nil &&
				payload.Event == string(model.ReplayUploadSuccess) {
				mock.once.Do(func() {
					close(mock.uploadSuccess)
				})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	apiClient, err := service.NewAuthJMService(service.JMSCoreHost(srv.URL))
	if err != nil {
		t.Fatalf("NewAuthJMService() error = %v", err)
	}
	mock.apiClient = apiClient
	return mock
}

func (m *mockReplayUploadServer) snapshotFiles() map[string][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := make(map[string][]byte, len(m.uploadedFiles))
	for name, data := range m.uploadedFiles {
		copied[name] = append([]byte(nil), data...)
	}
	return copied
}

func waitDirRemoved(t *testing.T, dir string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected upload cleanup to remove %s within %s", dir, timeout)
}

func newTestTunnelSession(sessionID, storageType string) *session.TunnelSession {
	created := common.NewUTCTime(time.Now().Add(-5 * time.Second))
	return &session.TunnelSession{
		ID: sessionID,
		ModelSession: &model.Session{
			ID:        sessionID,
			DateStart: created,
		},
		Created: created,
		TerminalConfig: &model.TerminalConfig{
			ReplayStorage: model.ReplayConfig{TypeName: storageType},
		},
	}
}

func startTestReplayRecorder(
	t *testing.T,
	sessionID string,
	addr string,
	maxSize int,
	apiClient *service.JMService,
) (*ReplayRecorder, context.CancelFunc) {
	t.Helper()
	recorder := &ReplayRecorder{
		tunnelSession: newTestTunnelSession(sessionID, "server"),
		SessionId:     sessionID,
		guacdAddr:     addr,
		conf:          guacd.NewConfiguration(),
		info:          guacd.NewClientInformation(),
		newPartChan:   make(chan struct{}, 1),
		MaxSize:       maxSize,
		apiClient:     apiClient,
	}
	if apiClient != nil {
		key, err := sshutil.GeneratePrivateKey(2048)
		if err != nil {
			t.Fatal(err)
		}
		recorder.tunnelSession.TerminalConfig.HostKey = string(sshutil.EncodePrivateKeyToPEM(key))
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	recorder.Start(ctx)
	return recorder, cancel
}

func assertStopWaitsUntilRelease(
	t *testing.T,
	recorder *ReplayRecorder,
	cancel context.CancelFunc,
	release func(),
) {
	t.Helper()
	cancel()
	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		recorder.Stop()
	}()

	select {
	case <-stopDone:
		t.Fatal("Stop() returned before in-flight recording finished")
	case <-time.After(50 * time.Millisecond):
	}

	release()
	waitChannel(t, stopDone, 3*time.Second, "Stop() completion after release")
}

func TestPartRecorderSkipsEmptyAndInvalidSyncArgs(t *testing.T) {
	addr := startMockGuacdServer(t, nil, func(_ int, _ net.Conn, rw *bufio.ReadWriter, dec *guacd.InstructionDecoder) {
		_ = writeGuacInstruction(rw, guacd.InstructionClientSync)
		_, _ = dec.ReadInstruction()
		_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "invalid-ts")
		_, _ = dec.ReadInstruction()
		_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "1000")
		_, _ = dec.ReadInstruction()
		_ = writeGuacInstruction(rw, "size", "0", "800", "600")
		_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "2500")
		_, _ = dec.ReadInstruction()
		_ = writeGuacInstruction(rw, guacd.InstructionClientDisconnect)
	})

	joinTunnel, err := guacd.NewTunnel(addr, guacd.NewConfiguration(), guacd.NewClientInformation())
	if err != nil {
		t.Fatalf("NewTunnel() error = %v", err)
	}
	defer joinTunnel.Close()

	const (
		partFilename = "sess-sync.0.part"
		metaFilename = "sess-sync.0.part.meta"
	)
	dir := t.TempDir()
	partPath := filepath.Join(dir, partFilename)
	metaPath := filepath.Join(dir, metaFilename)
	recorder := PartRecorder{
		Id:           "sess-sync",
		PartFilename: partFilename,
		PartFilePath: partPath,
		MetaFilename: metaFilename,
		MetaFilePath: metaPath,
		MaxSize:      1024 * 1024,
	}
	recorder.Start(context.Background(), joinTunnel)

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open temp dir root: %v", err)
	}
	defer root.Close()

	var meta PartMeta
	metaBytes, err := root.ReadFile(metaFilename)
	if err != nil {
		t.Fatalf("read part meta: %v", err)
	}
	if err = json.Unmarshal(metaBytes, &meta); err != nil {
		t.Fatalf("unmarshal part meta: %v", err)
	}
	if meta.StartTime != 1000 || meta.EndTime != 2500 || meta.Duration != 1500 {
		t.Fatalf("unexpected part meta = %+v", meta)
	}

	rawPart, err := root.ReadFile(partFilename)
	if err != nil {
		t.Fatalf("read part file: %v", err)
	}
	content := string(rawPart)
	if strings.Contains(content, "4.sync;") {
		t.Fatalf("part file unexpectedly retained empty-arg sync instruction: %q", content)
	}
	if strings.Contains(content, "invalid-ts") {
		t.Fatalf("part file unexpectedly retained invalid sync timestamp: %q", content)
	}

	scan, err := scanPartReplay(partPath)
	if err != nil {
		t.Fatalf("scanPartReplay() error = %v", err)
	}
	if scan.meta.StartTime != 1000 || scan.meta.EndTime != 2500 || scan.meta.Duration != 1500 {
		t.Fatalf("unexpected scan meta = %+v", scan.meta)
	}

	uploader := PartUploader{
		RootPath:  dir,
		SessionId: "sess-sync",
	}
	if err = uploader.CollectionPartFiles(); err != nil {
		t.Fatalf("CollectionPartFiles() error = %v", err)
	}
	partMetas, err := uploader.preCheckPartFiles()
	if err != nil {
		t.Fatalf("preCheckPartFiles() error = %v", err)
	}
	if len(partMetas) != 1 || partMetas[0].Duration != 1500 {
		t.Fatalf("unexpected preCheckPartFiles() result = %+v", partMetas)
	}
}

func TestReplayRecorderStopWaitsForRotatedPartOnCancel(t *testing.T) {
	sessionDir := t.TempDir()
	setTestSessionFolderPath(t, sessionDir)
	uploadServer := startMockReplayUploadServer(t)

	part0Closed := make(chan struct{})
	part1Ready := make(chan struct{})
	releasePart1 := make(chan struct{})
	var (
		releaseOnce   sync.Once
		part1Finished atomic.Bool
	)
	release := func() {
		releaseOnce.Do(func() {
			close(releasePart1)
		})
	}

	largePayload := strings.Repeat("a", 6*1024)
	shortPayload := strings.Repeat("b", 76)
	addr := startMockGuacdServer(t, nil, func(connIndex int, _ net.Conn, rw *bufio.ReadWriter, dec *guacd.InstructionDecoder) {
		switch connIndex {
		case 0:
			defer close(part0Closed)
			serveRotatingPart0(rw, dec, largePayload)
		case 1:
			_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "2000")
			_, _ = dec.ReadInstruction() // sync echo
			close(part1Ready)

			// Hold part 1 open until after cancel() + Stop() are invoked.
			<-releasePart1

			// Emit a ~135-byte, 1.5s valid tail so PartRecorder observes ctx.Done() and finishes.
			_ = writeGuacInstruction(rw, "blob", "0", shortPayload)
			_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "3500")
			_, _ = dec.ReadInstruction() // disconnect sent on ctx.Done()
			_, _ = dec.ReadInstruction() // sync echo
			part1Finished.Store(true)
			_ = writeGuacInstruction(rw, guacd.InstructionClientDisconnect)
		}
	})
	t.Cleanup(release)

	sessionID := "sess-rotate-stop"
	recorder, cancel := startTestReplayRecorder(t, sessionID, addr, 5*1024, uploadServer.apiClient)

	waitChannel(t, part0Closed, 3*time.Second, "part 0 rotation completion")
	waitChannel(t, part1Ready, 3*time.Second, "rotated part 1 start")

	assertStopWaitsUntilRelease(t, recorder, cancel, release)
	if !part1Finished.Load() {
		t.Fatal("Stop() returned before part 1 handler completed")
	}

	waitChannel(t, uploadServer.uploadSuccess, 5*time.Second, "PartUploader upload completion")
	waitDirRemoved(t, recorder.RootPath, 3*time.Second)

	uploaded := uploadServer.snapshotFiles()
	for _, wantName := range []string{
		sessionID + ".0.part.gz",
		sessionID + ".1.part.gz",
		sessionID + ".replay.sig",
		sessionID + ".replay.json",
	} {
		if _, ok := uploaded[wantName]; !ok {
			t.Fatalf("expected uploaded file %s, got %v", wantName, uploaded)
		}
	}

	var replayMeta SessionReplayMeta
	if err := json.Unmarshal(uploaded[sessionID+".replay.json"], &replayMeta); err != nil {
		t.Fatalf("unmarshal uploaded replay meta: %v", err)
	}
	if len(replayMeta.PartMetas) != 2 {
		t.Fatalf("expected 2 uploaded part metas, got %+v", replayMeta.PartMetas)
	}
	for _, part := range replayMeta.PartMetas {
		if part.SHA256 != fmt.Sprintf("%x", sha256.Sum256(uploaded[part.Name])) {
			t.Fatalf("wrong compressed file SHA-256 for %s", part.Name)
		}
	}
	tailMeta := replayMeta.PartMetas[1]
	if tailMeta.Duration != 1500 || tailMeta.Size == 0 || tailMeta.Size > 5*1024 {
		t.Fatalf("expected valid short tail part (<=5KB, 1.5s) to be preserved and uploaded, got %+v", tailMeta)
	}
}

func TestReplayRecorderCancelDuringRotationHandshakeDoesNotLeaveEmptyTail(t *testing.T) {
	sessionDir := t.TempDir()
	setTestSessionFolderPath(t, sessionDir)
	uploadServer := startMockReplayUploadServer(t)

	part0Closed := make(chan struct{})
	part1HandshakeEntered := make(chan struct{})
	releasePart1Handshake := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releasePart1Handshake)
		})
	}

	largePayload := strings.Repeat("x", 6*1024)
	addr := startMockGuacdServer(
		t,
		func(connIndex int) {
			if connIndex == 1 {
				close(part1HandshakeEntered)
				<-releasePart1Handshake
			}
		},
		func(connIndex int, _ net.Conn, rw *bufio.ReadWriter, dec *guacd.InstructionDecoder) {
			if connIndex == 0 {
				defer close(part0Closed)
				serveRotatingPart0(rw, dec, largePayload)
			}
		},
	)
	t.Cleanup(release)

	sessionID := "sess-rotate-handshake-cancel"
	recorder, cancel := startTestReplayRecorder(t, sessionID, addr, 5*1024, uploadServer.apiClient)

	waitChannel(t, part0Closed, 3*time.Second, "part 0 completion")
	waitChannel(t, part1HandshakeEntered, 3*time.Second, "part 1 handshake")

	assertStopWaitsUntilRelease(t, recorder, cancel, release)
	waitChannel(t, uploadServer.uploadSuccess, 5*time.Second, "upload success after canceled rotation handshake")
	waitDirRemoved(t, recorder.RootPath, 3*time.Second)

	uploaded := uploadServer.snapshotFiles()
	if _, ok := uploaded[sessionID+".0.part.gz"]; !ok {
		t.Fatalf("expected part 0 to be uploaded, got %v", uploaded)
	}
	if _, ok := uploaded[sessionID+".1.part.gz"]; ok {
		t.Fatalf("unexpected part 1 uploaded after cancel during handshake: %v", uploaded)
	}
}

func TestReplayRecorderConcurrentCancelAndRotationNoRace(t *testing.T) {
	sessionDir := t.TempDir()
	setTestSessionFolderPath(t, sessionDir)

	for i := 0; i < 20; i++ {
		rotating := make(chan struct{}, 1)
		addr := startMockGuacdServer(t, nil, func(connIndex int, _ net.Conn, rw *bufio.ReadWriter, dec *guacd.InstructionDecoder) {
			if connIndex == 0 {
				_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "1000")
				_, _ = dec.ReadInstruction() // sync echo
				_, _ = dec.ReadInstruction() // disconnect after exceeding MaxSize
				select {
				case rotating <- struct{}{}:
				default:
				}
				_ = writeGuacInstruction(rw, guacd.InstructionClientDisconnect)
				return
			}
			_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "2000")
			_, _ = dec.ReadInstruction()
			_ = writeGuacInstruction(rw, guacd.InstructionClientDisconnect)
		})

		sessionID := fmt.Sprintf("sess-race-%d", i)
		recorder, cancel := startTestReplayRecorder(t, sessionID, addr, 1, nil)

		waitChannel(t, rotating, 3*time.Second, fmt.Sprintf("iteration %d rotation signal", i))

		// Cancel and stop right at the rotation boundary while part 0 exits and run() wakes up.
		cancel()
		recorder.Stop()
	}
}

func TestReplayRecorderCleanFailedPartFileReplayPreservesValidShortTailPart(t *testing.T) {
	dir := t.TempDir()
	sessionID := "sess-short-tail"
	recorder := &ReplayRecorder{
		SessionId:    sessionID,
		RootPath:     dir,
		currentIndex: 1,
	}

	part0Path := filepath.Join(dir, recorder.GetPartFilenameByIndex(0))
	part1Path := filepath.Join(dir, recorder.GetPartFilenameByIndex(1))

	part0Content := formatGuacInstructions(
		guacd.NewInstruction(guacd.InstructionClientSync, "1000"),
		guacd.NewInstruction("blob", "0", strings.Repeat("a", 6*1024)),
		guacd.NewInstruction(guacd.InstructionClientSync, "2000"),
		guacd.NewInstruction(guacd.InstructionClientDisconnect),
	)
	// ~135 bytes, 1.5s valid tail part matching real short session ending.
	part1Content := formatGuacInstructions(
		guacd.NewInstruction(guacd.InstructionClientSync, "2000"),
		guacd.NewInstruction("blob", "0", strings.Repeat("b", 76)),
		guacd.NewInstruction(guacd.InstructionClientSync, "3500"),
		guacd.NewInstruction(guacd.InstructionClientDisconnect),
	)

	if len(part1Content) > 5*1024 {
		t.Fatalf("expected short tail part <= 5KB, got %d bytes", len(part1Content))
	}

	for path, content := range map[string][]byte{
		part0Path:              []byte(part0Content),
		part0Path + MetaSuffix: []byte(`{"start":1000,"end":2000,"duration":1000}`),
		part1Path:              []byte(part1Content),
		part1Path + MetaSuffix: []byte(`{"start":2000,"end":3500,"duration":1500}`),
	} {
		if err := os.WriteFile(path, content, os.ModePerm); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	recorder.CleanFailedPartFileReplay()

	for _, path := range []string{part0Path, part0Path + MetaSuffix, part1Path, part1Path + MetaSuffix} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected %s to remain after CleanFailedPartFileReplay: %v", path, err)
		}
	}

	scan, err := scanPartReplay(part1Path)
	if err != nil {
		t.Fatalf("scanPartReplay(short tail) error = %v", err)
	}
	if scan.meta.Duration != 1500 || scan.meta.Size != int64(len(part1Content)) {
		t.Fatalf("unexpected short tail scan meta = %+v", scan.meta)
	}

	uploader := PartUploader{
		RootPath:  dir,
		SessionId: sessionID,
	}
	if err = uploader.CollectionPartFiles(); err != nil {
		t.Fatalf("CollectionPartFiles() error = %v", err)
	}
	metas, err := uploader.preCheckPartFiles()
	if err != nil {
		t.Fatalf("preCheckPartFiles() error = %v", err)
	}
	if len(metas) != 2 || metas[1].Duration != 1500 {
		t.Fatalf("unexpected preCheckPartFiles() metas = %+v", metas)
	}
}

func TestPartUploaderRecoversAfterFirstSigningFailure(t *testing.T) {
	key, err := sshutil.GeneratePrivateKey(2048)
	if err != nil {
		t.Fatal(err)
	}
	hostKey := string(sshutil.EncodePrivateKeyToPEM(key))
	for _, mode := range []string{"missing", "short", "damaged"} {
		t.Run(mode, func(t *testing.T) { checkFirstSigningRetry(t, mode, hostKey) })
	}
}

func checkFirstSigningRetry(t *testing.T, mode, hostKey string) {
	t.Helper()
	srv := startMockReplayUploadServer(t)
	cfg := newTestTunnelSession("sess", "server").TerminalConfig
	dir := newReplayCapture(t)
	run := func() {
		p := PartUploader{RootPath: dir, SessionId: "sess", TermCfg: cfg, ApiClient: srv.apiClient}
		p.Start()
	}
	run()
	if len(srv.snapshotFiles()) != 0 || srv.confirmed.Load() {
		t.Fatal("published without a signing key")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const staged = "upload/sess.1.part.gz"
	complete, err := root.ReadFile(staged)
	if err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "short":
		err = root.WriteFile("sess.1.part", []byte("4.sync,4.3000;"), 0600)
	case "missing":
		err = root.Remove("sess.1.part")
	case "damaged":
		err = errors.Join(root.Remove("sess.1.part"), root.WriteFile(staged, complete[:len(complete)-1], 0600))
	}
	if err != nil {
		t.Fatal(err)
	}
	cfg.HostKey = hostKey
	run()
	files := srv.snapshotFiles()
	if mode == "damaged" {
		if _, err := root.Stat(staged); err != nil || srv.confirmed.Load() || len(files) != 0 {
			t.Fatal("lost or published an incomplete recording", err)
		}
	} else if !srv.confirmed.Load() || len(files) != 4 || !bytes.Equal(files["sess.1.part.gz"], complete) {
		t.Fatal("did not recover the complete tail")
	}
}

func TestPartUploaderKeepsSignatureUntilConfirmed(t *testing.T) {
	server := startMockReplayUploadServer(t)
	key, err := sshutil.GeneratePrivateKey(2048)
	if err != nil {
		t.Fatal(err)
	}
	cfg := newTestTunnelSession("sess", "server").TerminalConfig
	cfg.HostKey = string(sshutil.EncodePrivateKeyToPEM(key))
	dir := newReplayCapture(t)
	run := func() map[string][]byte {
		server.mu.Lock()
		clear(server.uploadedFiles)
		server.mu.Unlock()
		p := PartUploader{RootPath: dir, SessionId: "sess", TermCfg: cfg, ApiClient: server.apiClient}
		p.Start()
		return server.snapshotFiles()
	}
	server.failConfirmation.Store(true)
	first := run()
	if len(first) != 4 || len(first["sess.replay.sig"]) == 0 {
		t.Fatal("incomplete signed bundle")
	}
	tail := filepath.Join(dir, "sess.1.part")
	if err := os.WriteFile(tail, []byte("4.sync,4.3000;"), 0600); err != nil {
		t.Fatal(err)
	}
	assertSameReplay(t, first, run())
	if err := os.Remove(tail); err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(dir, "upload", "sess.1.part.gz")
	// Recover from an interrupted manifest rename with a missing compressed tail.
	manifest := filepath.Join(dir, "upload", "sess.replay.json")
	if err := os.Rename(manifest, manifest+".pending"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(part); err != nil {
		t.Fatal(err)
	}
	server.failConfirmation.Store(false)
	if len(run()) != 0 {
		t.Fatal("uploaded an incomplete recording")
	}
	if err := os.WriteFile(part, first["sess.1.part.gz"], 0600); err != nil {
		t.Fatal(err)
	}
	assertSameReplay(t, first, run())
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("confirmed recording was retained", err)
	}
}

func newReplayCapture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, data := range map[string]string{
		"sess.json":   `{"date_start":"2026-01-01T01:00:00Z","date_end":"2026-01-01T01:00:02Z"}`,
		"sess.0.part": "4.sync,4.1000;4.sync,4.2000;",
		"sess.1.part": "4.sync,4.3000;4.sync,4.4000;",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func assertSameReplay(t *testing.T, expected, actual map[string][]byte) {
	t.Helper()
	for name, data := range expected {
		if !bytes.Equal(actual[name], data) {
			t.Fatalf("confirmation retry changed %s", name)
		}
	}
}

func TestWorkerChecksEveryPartBeforeHandoff(t *testing.T) {
	for _, mode := range []string{"changed", "prepared", "legacy", "crc", "truncated", "length"} {
		t.Run(mode, func(t *testing.T) { checkWorkerHandoff(t, mode) })
	}
}

func checkWorkerHandoff(t *testing.T, mode string) {
	t.Helper()
	p, dir, expected := stageWorkerReplay(t, mode)
	var requests atomic.Int32
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if requests.Add(1) == 1 {
			checkWorkerMetadata(t, r, expected)
			fmt.Fprint(w, `{"id":"task"}`)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer worker.Close()
	client := videoworker.NewClient(worker.URL, model.AccessKey{ID: "test", Secret: "test"}, false)
	var fallback bool
	p.uploadToStorageWith(dir, config.Config{EnableVideoWorker: true}, client.CreateReplaySessionTask, func(string) { fallback = true })
	_, err := os.Stat(filepath.Join(p.RootPath, "sid.1.part"))
	if mode != "prepared" && mode != "legacy" {
		if requests.Load() != 0 || !fallback || err != nil {
			t.Fatal("changed part reached Worker or was removed", requests.Load(), err)
		}
		checkDamagedReplayFallback(t, p, dir)
	} else if requests.Load() != 3 || fallback || !os.IsNotExist(err) {
		t.Fatal("expected worker handoff and cleanup", requests.Load(), err)
	}
}

func checkDamagedReplayFallback(t *testing.T, p *PartUploader, dir string) {
	t.Helper()
	server := startMockReplayUploadServer(t)
	key, err := sshutil.GeneratePrivateKey(2048)
	if err != nil {
		t.Fatal(err)
	}
	p.ApiClient = server.apiClient
	p.TermCfg = newTestTunnelSession(p.SessionId, "server").TerminalConfig
	p.TermCfg.HostKey = string(sshutil.EncodePrivateKeyToPEM(key))
	p.uploadToOriginalStorage(dir)
	if len(server.snapshotFiles()) != 0 || server.confirmed.Load() {
		t.Fatal("published a damaged recording after Worker rejection")
	}
	if _, err := os.Stat(filepath.Join(dir, "sid.replay.sig")); !os.IsNotExist(err) {
		t.Fatal("signed a damaged recording", err)
	}
	root, err := os.OpenRoot(p.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if data, err := root.ReadFile("sid.1.part"); err != nil || string(data) != workerStream {
		t.Fatal("did not retain the original tail", err)
	}
}

const workerStream = "4.sync,1.1;"

func stageWorkerReplay(t *testing.T, mode string) (*PartUploader, string, []string) {
	t.Helper()
	p := PartUploader{SessionId: "sid", RootPath: t.TempDir(), TermCfg: &model.TerminalConfig{LicenseIsValid: true}}
	p.replayMeta.Session = *newTestTunnelSession(p.SessionId, "server").ModelSession
	dir := filepath.Join(p.RootPath, "upload")
	for _, name := range []string{"sid.0.part", "sid.1.part"} {
		if err := os.WriteFile(filepath.Join(p.RootPath, name), []byte(workerStream), 0600); err != nil {
			t.Fatal(err)
		}
		p.replayMeta.PartMetas = append(p.replayMeta.PartMetas, PartFileMeta{Name: name + ".gz"})
	}
	if err := p.replayMeta.Prepare(p.RootPath, dir); err != nil {
		t.Fatal(err)
	}
	expected := []string{p.replayMeta.PartMetas[0].SHA256, p.replayMeta.PartMetas[1].SHA256}
	if mode != "prepared" && mode != "changed" {
		for i := range p.replayMeta.PartMetas {
			p.replayMeta.PartMetas[i].SHA256 = ""
		}
	}
	if mode == "length" {
		p.replayMeta.PartMetas[1].Size--
	}
	if err := p.replayMeta.PublishForWorker(dir); err != nil {
		t.Fatal(err)
	}
	if mode == "changed" || mode == "truncated" || mode == "crc" {
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		const part = "sid.1.part.gz"
		data, err := root.ReadFile(part)
		if err != nil {
			t.Fatal(err)
		}
		switch mode {
		case "crc":
			data[len(data)-8]++
		case "truncated":
			data = data[:len(data)-1]
		default:
			data[4]++
		}
		if err := root.WriteFile(part, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return &p, dir, expected
}

func checkWorkerMetadata(t *testing.T, r *http.Request, expected []string) {
	t.Helper()
	var req videoworker.CreateReplayTaskRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Meta.Files) != len(expected) {
		t.Error("invalid worker request", err)
		return
	}
	for i, file := range req.Meta.Files {
		if file.SHA256 != "" || file.Checksum != expected[i] || file.Size != int64(len(workerStream)) {
			t.Error("unexpected worker metadata", file)
		}
	}
}

func TestPartUploaderSkipsOnlyEmptyTail(t *testing.T) {
	const valid = "4.sync,4.1000;"
	for _, tc := range []struct {
		name    string
		parts   []string
		wantErr bool
	}{
		{"empty tail", []string{valid, ""}, false},
		{"disconnect only", []string{valid, "10.disconnect;"}, false},
		{"only part", []string{"10.disconnect;"}, true},
		{"empty middle", []string{valid, "", valid}, true},
		{"data without sync", []string{valid, "4.size,1.0,3.800,3.600;10.disconnect;"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uploader := PartUploader{RootPath: t.TempDir(), SessionId: "sess"}
			for i, content := range tc.parts {
				path := filepath.Join(uploader.RootPath, fmt.Sprintf("sess.%d.part", i))
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := uploader.CollectionPartFiles(); err != nil {
				t.Fatal(err)
			}
			metas, err := uploader.preCheckPartFiles()
			if (err != nil) != tc.wantErr {
				t.Fatalf("preCheckPartFiles() error = %v, wantErr %v", err, tc.wantErr)
			}
			if err == nil && (len(metas) != 1 || metas[0].Name != "sess.0.part.gz") {
				t.Fatalf("unexpected upload manifest: %+v", metas)
			}
		})
	}
}

func TestReplayRecorderNullStorageAndNilConfigGuards(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)
	sessionDir := t.TempDir()
	setTestSessionFolderPath(t, sessionDir)

	// Nil tunnelSession must not panic in Start/Stop/WriteSessionMeta.
	nilSessionRecorder := &ReplayRecorder{
		SessionId: "sess-nil-session",
		RootPath:  t.TempDir(),
	}
	nilSessionRecorder.Start(context.Background())
	nilSessionRecorder.WriteSessionMeta(common.NewNowUTCTime())
	nilSessionRecorder.Stop()

	// Nil TerminalConfig must not panic in Start/Stop.
	nilCfgRecorder := &ReplayRecorder{
		tunnelSession: &session.TunnelSession{ID: "sess-nil-cfg"},
		SessionId:     "sess-nil-cfg",
	}
	nilCfgRecorder.Start(context.Background())
	nilCfgRecorder.Stop()

	// Nil ModelSession must not panic in WriteSessionMeta and must not write a file.
	nilModelDir := t.TempDir()
	nilModelRecorder := &ReplayRecorder{
		tunnelSession: &session.TunnelSession{
			ID: "sess-nil-model",
			TerminalConfig: &model.TerminalConfig{
				ReplayStorage: model.ReplayConfig{TypeName: "server"},
			},
		},
		SessionId: "sess-nil-model",
		RootPath:  nilModelDir,
	}
	nilModelRecorder.WriteSessionMeta(common.NewNowUTCTime())
	if _, err := os.Stat(filepath.Join(nilModelDir, "sess-nil-model.json")); !os.IsNotExist(err) {
		t.Fatalf("WriteSessionMeta() with nil ModelSession unexpectedly created file, err = %v", err)
	}

	// Null storage must not record or write session meta into cwd on Stop().
	nullRecorder := &ReplayRecorder{
		tunnelSession: newTestTunnelSession("sess-null", "null"),
		SessionId:     "sess-null",
	}
	nullRecorder.Start(context.Background())
	nullRecorder.Stop()
	if _, err := os.Stat(filepath.Join(workDir, "sess-null.json")); !os.IsNotExist(err) {
		t.Fatalf("null storage Stop() unexpectedly wrote session meta into cwd, err = %v", err)
	}

	// Empty RootPath must not write session meta into cwd on Stop() or WriteSessionMeta().
	emptyRootRecorder := &ReplayRecorder{
		tunnelSession: newTestTunnelSession("sess-empty-root", "server"),
		SessionId:     "sess-empty-root",
	}
	emptyRootRecorder.WriteSessionMeta(common.NewNowUTCTime())
	emptyRootRecorder.Stop()
	if _, err := os.Stat(filepath.Join(workDir, "sess-empty-root.json")); !os.IsNotExist(err) {
		t.Fatalf("empty RootPath unexpectedly wrote session meta into cwd, err = %v", err)
	}
}
