package tunnel

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/lion/guacd"
	"github.com/jumpserver/koko/pkg/lion/session"
	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
)

func startMockGuacdServer(t *testing.T, handler func(connIndex int, conn net.Conn, rw *bufio.ReadWriter, dec *guacd.InstructionDecoder)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock guacd: %v", err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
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
			idx := int(connCount.Add(1)) - 1
			wg.Add(1)
			go func(c net.Conn, n int) {
				defer wg.Done()
				defer c.Close()
				rw := bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c))
				dec := guacd.NewInstructionDecoder(rw.Reader)
				if err := performMockGuacdHandshake(rw, dec); err != nil {
					return
				}
				handler(n, c, rw, dec)
			}(conn, idx)
		}
	}()
	return ln.Addr().String()
}

func performMockGuacdHandshake(rw *bufio.ReadWriter, dec *guacd.InstructionDecoder) error {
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
	return writeGuacInstruction(rw, "ready", "conn-1")
}

func writeGuacInstruction(rw *bufio.ReadWriter, opcode string, args ...string) error {
	inst := guacd.NewInstruction(opcode, args...)
	if _, err := rw.WriteString(inst.String()); err != nil {
		return err
	}
	return rw.Flush()
}

func TestPartRecorderHandlesEmptySyncArgsAndFilePerms(t *testing.T) {
	addr := startMockGuacdServer(t, func(_ int, _ net.Conn, rw *bufio.ReadWriter, dec *guacd.InstructionDecoder) {
		_ = writeGuacInstruction(rw, guacd.InstructionClientSync)
		_, _ = dec.ReadInstruction()
		_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "1000")
		_, _ = dec.ReadInstruction()
		_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "2500")
		_, _ = dec.ReadInstruction()
		_ = writeGuacInstruction(rw, guacd.InstructionClientDisconnect)
	})

	tunnel, err := guacd.NewTunnel(addr, guacd.NewConfiguration(), guacd.NewClientInformation())
	if err != nil {
		t.Fatalf("NewTunnel() error = %v", err)
	}
	defer tunnel.Close()

	dir := t.TempDir()
	partPath := filepath.Join(dir, "sess.0.part")
	metaPath := partPath + MetaSuffix
	recorder := PartRecorder{
		Id:           "sess",
		PartFilename: "sess.0.part",
		PartFilePath: partPath,
		MetaFilename: "sess.0.part.meta",
		MetaFilePath: metaPath,
		MaxSize:      1024 * 1024,
	}
	recorder.Start(context.Background(), tunnel)

	var meta PartMeta
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read part meta: %v", err)
	}
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		t.Fatalf("unmarshal part meta: %v", err)
	}
	if meta.StartTime != 1000 || meta.EndTime != 2500 || meta.Duration != 1500 {
		t.Fatalf("unexpected part meta = %+v", meta)
	}

	for _, filePath := range []string{partPath, metaPath} {
		info, statErr := os.Stat(filePath)
		if statErr != nil {
			t.Fatalf("stat %s: %v", filePath, statErr)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("%s perm = %#o, expected no group/other permissions", filePath, perm)
		}
	}
}

func TestReplayRecorderRotationHasNoIndexRace(t *testing.T) {
	part1Started := make(chan struct{}, 1)
	addr := startMockGuacdServer(t, func(connIndex int, _ net.Conn, rw *bufio.ReadWriter, dec *guacd.InstructionDecoder) {
		if connIndex == 0 {
			_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "1000")
			_, _ = dec.ReadInstruction() // sync echo
			_, _ = dec.ReadInstruction() // disconnect after exceeding MaxSize
			_ = writeGuacInstruction(rw, guacd.InstructionClientDisconnect)
			return
		}
		select {
		case part1Started <- struct{}{}:
		default:
		}
		_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "2000")
		_, _ = dec.ReadInstruction()
		_ = writeGuacInstruction(rw, guacd.InstructionClientDisconnect)
	})

	dir := t.TempDir()
	recorder := &ReplayRecorder{
		SessionId:   "sess-rotate",
		guacdAddr:   addr,
		conf:        guacd.NewConfiguration(),
		info:        guacd.NewClientInformation(),
		newPartChan: make(chan struct{}, 1),
		MaxSize:     1,
		RootPath:    dir,
	}

	ctx, cancel := context.WithCancel(context.Background())
	recorder.wg.Add(1)
	go recorder.run(ctx)

	stopReaders := make(chan struct{})
	var readerWg sync.WaitGroup
	readerWg.Add(1)
	go func() {
		defer readerWg.Done()
		for {
			select {
			case <-stopReaders:
				return
			default:
				_ = recorder.GetPartFilename()
			}
		}
	}()

	select {
	case <-part1Started:
	case <-time.After(3 * time.Second):
		cancel()
		close(stopReaders)
		readerWg.Wait()
		t.Fatal("timed out waiting for rotated part 1 to start")
	}

	cancel()
	recorder.wg.Wait()
	close(stopReaders)
	readerWg.Wait()

	for _, idx := range []int{0, 1} {
		partPath := filepath.Join(dir, recorder.GetPartFilenameByIndex(idx))
		if _, err := os.Stat(partPath); err != nil {
			t.Fatalf("expected part file %s to exist: %v", partPath, err)
		}
	}
}

func TestReplayRecorderExitSignalDuringShutdownDoesNotDeadlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	syncEchoed := make(chan struct{}, 1)
	addr := startMockGuacdServer(t, func(_ int, _ net.Conn, rw *bufio.ReadWriter, dec *guacd.InstructionDecoder) {
		_ = writeGuacInstruction(rw, guacd.InstructionClientSync, "1000")
		_, _ = dec.ReadInstruction() // sync echo (PartRecorder is about to hit MaxSize & call ExitSignal)
		_, _ = dec.ReadInstruction() // disconnect written right before ExitSignal()
		select {
		case syncEchoed <- struct{}{}:
		default:
		}
		_ = writeGuacInstruction(rw, guacd.InstructionClientDisconnect)
	})

	recorder := &ReplayRecorder{
		SessionId:   "sess-deadlock",
		guacdAddr:   addr,
		conf:        guacd.NewConfiguration(),
		info:        guacd.NewClientInformation(),
		newPartChan: make(chan struct{}, 1),
		MaxSize:     1,
		RootPath:    t.TempDir(),
	}
	// Pre-fill newPartChan so an unguarded blocking send in ExitSignal would deadlock once ctx is canceled.
	recorder.newPartChan <- struct{}{}

	recorder.wg.Add(1)
	go recorder.recordReplay(ctx, &recorder.wg, 0)

	select {
	case <-syncEchoed:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for PartRecorder to reach ExitSignal")
	}

	// Give PartRecorder a brief moment to enter ExitSignal, then cancel ctx.
	time.Sleep(20 * time.Millisecond)
	cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		recorder.wg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("recordReplay deadlocked in ExitSignal after context cancellation")
	}
}

func TestReplayRecorderCleanFailedPartFileReplayCleansTrailingPartsOnly(t *testing.T) {
	t.Run("removes trailing small parts including last index", func(t *testing.T) {
		dir := t.TempDir()
		recorder := &ReplayRecorder{
			SessionId:    "sess-clean",
			RootPath:     dir,
			currentIndex: 2, // part 2 missing on disk, part 1 small, part 0 valid
		}

		part0 := filepath.Join(dir, recorder.GetPartFilenameByIndex(0))
		part0Meta := part0 + MetaSuffix
		part1 := filepath.Join(dir, recorder.GetPartFilenameByIndex(1))
		part1Meta := part1 + MetaSuffix

		for path, content := range map[string][]byte{
			part0:     make([]byte, 6*1024),
			part0Meta: []byte(`{}`),
			part1:     make([]byte, 128),
			part1Meta: []byte(`{}`),
		} {
			if err := os.WriteFile(path, content, replayFilePerm); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
		}

		recorder.CleanFailedPartFileReplay()

		if _, err := os.Stat(part0); err != nil {
			t.Fatalf("expected valid part 0 to remain: %v", err)
		}
		if _, err := os.Stat(part0Meta); err != nil {
			t.Fatalf("expected valid part 0 meta to remain: %v", err)
		}
		if _, err := os.Stat(part1); !os.IsNotExist(err) {
			t.Fatalf("expected trailing small part 1 to be removed, stat err = %v", err)
		}
		if _, err := os.Stat(part1Meta); !os.IsNotExist(err) {
			t.Fatalf("expected trailing small part 1 meta to be removed, stat err = %v", err)
		}
	})

	t.Run("does not delete middle part when later valid part exists", func(t *testing.T) {
		dir := t.TempDir()
		recorder := &ReplayRecorder{
			SessionId:    "sess-keep-middle",
			RootPath:     dir,
			currentIndex: 2,
		}

		part0 := filepath.Join(dir, recorder.GetPartFilenameByIndex(0))
		part1 := filepath.Join(dir, recorder.GetPartFilenameByIndex(1))
		part2 := filepath.Join(dir, recorder.GetPartFilenameByIndex(2))

		for path, content := range map[string][]byte{
			part0: make([]byte, 6*1024),
			part1: make([]byte, 128),
			part2: make([]byte, 6*1024),
		} {
			if err := os.WriteFile(path, content, replayFilePerm); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
		}

		recorder.CleanFailedPartFileReplay()

		for _, path := range []string{part0, part1, part2} {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("expected %s to remain to keep continuous sequence: %v", path, err)
			}
		}
	})
}

func TestReplayRecorderNullStorageStopAndSessionMetaPerms(t *testing.T) {
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	workDir := t.TempDir()
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	// Nil TerminalConfig must not panic in Start/Stop.
	nilCfgRecorder := &ReplayRecorder{
		tunnelSession: &session.TunnelSession{ID: "sess-nil-cfg"},
		SessionId:     "sess-nil-cfg",
	}
	nilCfgRecorder.Start(context.Background())
	nilCfgRecorder.Stop()

	ts := &session.TunnelSession{
		ID:           "sess-null",
		ModelSession: &model.Session{ID: "sess-null"},
		Created:      common.NewNowUTCTime(),
		TerminalConfig: &model.TerminalConfig{
			ReplayStorage: model.ReplayConfig{TypeName: "null"},
		},
	}
	nullRecorder := &ReplayRecorder{
		tunnelSession: ts,
		SessionId:     ts.ID,
	}
	nullRecorder.Start(context.Background())
	nullRecorder.Stop()

	if _, err := os.Stat(filepath.Join(workDir, ts.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("null storage Stop() unexpectedly wrote session meta into cwd, err = %v", err)
	}

	metaDir := t.TempDir()
	metaRecorder := &ReplayRecorder{
		tunnelSession: ts,
		SessionId:     "sess-meta",
		RootPath:      metaDir,
	}
	metaRecorder.WriteSessionMeta(ts.Created)
	metaInfo, err := os.Stat(filepath.Join(metaDir, "sess-meta.json"))
	if err != nil {
		t.Fatalf("stat session meta: %v", err)
	}
	if perm := metaInfo.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("session meta perm = %#o, expected no group/other permissions", perm)
	}
}
