package httpd

import (
	"crypto/sha256"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/jumpserver/koko/pkg/httpd/ws"
	"github.com/jumpserver/koko/sdk-go/model"
)

type transferWriteTestFS struct{ sftpFileSystem }

func (transferWriteTestFS) CheckUploadSize(string, int64) error { return nil }

func (transferWriteTestFS) Stat(path string) (os.FileInfo, error) { return os.Stat(path) }
func (transferWriteTestFS) CommitUploadWithPolicy(stage, target, _ string) (*model.FTPLog, error) {
	return nil, os.Rename(stage, target)
}

func TestConcurrentSFTPUploads(t *testing.T) {
	dir := t.TempDir()
	u := newSFTPVolume(transferWriteTestFS{}, nil)
	u.openWrite = func(path string, create bool) (transferIO, error) {
		return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	}
	for _, id := range []string{"a", "b"} {
		if _, err := u.prepareTransfer(id, filepath.Join(dir, id), 1, "ask"); err != nil {
			t.Fatal(err)
		}
		if _, err := u.prepareTransfer("other", filepath.Join(dir, "a"), 1, "ask"); err == nil {
			t.Fatal("same target admitted twice")
		}
	}
	if _, err := u.prepareTransfer("third", filepath.Join(dir, "c"), 1, "ask"); err == nil {
		t.Fatal("third transfer admitted")
	}
	var wg sync.WaitGroup
	for _, id := range []string{"a", "b"} {
		wg.Go(func() {
			data, target := []byte(id), filepath.Join(dir, id)
			write, err := u.prepareTransferWrite(id, target, 1, 0, sha256Hex(data), data)
			if err != nil {
				t.Error(err)
				return
			}
			if _, err = write(); err != nil {
				t.Error(err)
				return
			}
			var chain checksumChain
			chain.push(sha256.Sum256(data))
			if _, err := u.commitTransfer(id, target, 1, 1, chain.hex(), "session"); err != nil {
				t.Error(err)
				return
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != id {
				t.Errorf("%s = %q, %v", target, got, err)
			}
		})
	}
	wg.Wait()
}

func TestWebSFTPLegacyClient(t *testing.T) {
	replies := make(chan *Message, 1)
	handler := newWebSFTP(&UserWebsocket{
		conn:           ws.NewSocket(nil, httptest.NewRequest("GET", "/", nil)),
		messageChannel: replies,
	})
	close(handler.ready)
	caps, err := json.Marshal(handler.WebsocketCapabilities())
	if err != nil || !strings.Contains(string(caps), `"transfer_binary":true`) {
		t.Errorf("missing binary transfer capability: %s, %v", caps, err)
	}
	for _, cmd := range []string{"upload", "save"} {
		handler.HandleMessage(&Message{Id: "old", Type: SFTPData, Cmd: cmd, Data: "{}"})
		reply := <-replies
		if reply.Id != "old" || reply.Type != SFTPData || reply.Cmd != cmd || !strings.Contains(reply.Err, "Upgrade") {
			t.Errorf("unexpected %s reply: %+v", cmd, reply)
		}
	}
}

func TestWebSFTPTransferWriteOrder(t *testing.T) {
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)
	file, err := os.CreateTemp(t.TempDir(), "upload")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	const transferID, target = "ordered", "/upload"
	stage, err := transferStagePath(target, transferID)
	if err != nil {
		t.Fatal(err)
	}
	volume := newSFTPVolume(transferWriteTestFS{}, nil)
	writer, err := volume.writerLocked(transferID, target, stage, 2)
	if err != nil {
		t.Fatal(err)
	}
	writer.file = file
	responses := make(chan *Message, 2)
	handler := newWebSFTP(&UserWebsocket{
		conn:           ws.NewSocket(nil, httptest.NewRequest("GET", "/", nil)),
		messageChannel: responses,
		done:           make(chan struct{}),
	})
	handler.volume = volume
	close(handler.ready)
	var text Message
	if err := json.Unmarshal([]byte(`{"type":"SFTP_DATA","cmd":"transfer_write","id":"text","raw":"YQ=="}`), &text); err != nil || text.Raw != nil {
		t.Fatalf("unexpected JSON payload: %v, %v", text.Raw, err)
	}
	handler.HandleMessage(&text)
	if reply := <-responses; reply.Id != "text" || reply.Err == "" {
		t.Fatal("accepted a text transfer payload")
	}
	var messages [2]Message
	for index := range messages {
		data := []byte{byte('a' + index)}
		metadata, err := json.Marshal(webSftpRequest{
			TransferID: transferID, Path: target, Size: 2,
			OffSet: int64(index), SHA256: sha256Hex(data),
		})
		if err != nil {
			t.Fatal(err)
		}
		messages[index] = Message{Id: string(data), Type: SFTPData, Cmd: "transfer_write", Data: string(metadata), Raw: data}
		frame, err := encodeSftpBinaryFrame(&messages[index])
		if err != nil {
			t.Fatal(err)
		}
		messages[index] = Message{Type: TerminalBinary, Raw: frame}
	}
	// Queue adjacent chunks before workers run, allowing the later write
	// to finish first while admission must follow WebSocket receive order.
	for index := range messages {
		handler.HandleMessage(&messages[index])
	}
	handler.pending.Wait()
	for range messages {
		response := <-responses
		if response.Err != "" {
			t.Fatalf("ordered chunk %s failed: %s", response.Id, response.Err)
		}
	}
	var contents [2]byte
	if _, err := file.ReadAt(contents[:], 0); err != nil || string(contents[:]) != "ab" {
		t.Fatalf("uploaded contents = %q, err = %v", contents, err)
	}
	checksum, err := chainReaderAt(file, 2, 1, nil, nil)
	if err != nil || checksum != writer.chain.hex() {
		t.Fatalf("upload checksum differs from stored bytes: %v", err)
	}
}

func TestWebSFTPBinaryPayloadLimits(t *testing.T) {
	data := make([]byte, transferChunkMaxSize+1)
	msg := &Message{Id: "editor", Type: SFTPData, Cmd: "save", Raw: data}
	frame, err := encodeSftpBinaryFrame(msg)
	if err != nil {
		t.Fatal(err)
	}
	if parsed, err := parseSftpBinaryFrame(frame); err != nil || len(parsed.Raw) != len(data) {
		t.Fatalf("editor save rejected: %v", err)
	}
	msg.Cmd = "transfer_write"
	if _, err := encodeSftpBinaryFrame(msg); err == nil {
		t.Fatal("accepted an oversized transfer chunk")
	}
}

func TestPrepareTransferWriteValidation(t *testing.T) {
	const transferID, target = "validation", "/upload"
	stage, err := transferStagePath(target, transferID)
	if err != nil {
		t.Fatal(err)
	}
	volume := newSFTPVolume(transferWriteTestFS{}, nil)
	writer, err := volume.writerLocked(transferID, target, stage, 2)
	if err != nil {
		t.Fatal(err)
	}
	writer.file = new(os.File)
	data := []byte("a")
	for _, test := range []struct {
		offset   int64
		checksum string
	}{
		{offset: 0, checksum: sha256Hex([]byte("b"))},
		{offset: 1, checksum: sha256Hex(data)},
	} {
		if write, err := volume.prepareTransferWrite(transferID, target, 2, test.offset, test.checksum, data); err == nil || write != nil {
			t.Fatal("accepted a corrupt or out-of-order chunk")
		}
	}
	volume.openWrite = func(string, bool) (transferIO, error) {
		return os.CreateTemp(t.TempDir(), "stage")
	}
	if _, err := volume.prepareTransferWrite("other", "/other", 2, 1, sha256Hex(data), data); err == nil || len(volume.transferWrites) != 1 {
		t.Fatal("invalid initial offset retained a writer")
	}
}

type downloadTestFile struct {
	*os.File
	stats int
}

func (f *downloadTestFile) Stat() (os.FileInfo, error) {
	f.stats++
	return f.File.Stat()
}

func TestWebSFTPDownloadStats(t *testing.T) {
	for _, change := range []bool{false, true} {
		file, err := os.CreateTemp(t.TempDir(), "source")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString("abcd"); err != nil {
			t.Fatal(err)
		}
		source := &downloadTestFile{File: file}
		volume := newSFTPVolume(nil, nil)
		volume.openRead = func(string) (transferIO, error) { return source, nil }
		for i := range 4 {
			if change && i == 3 {
				if _, err := file.WriteString("e"); err != nil {
					t.Fatal(err)
				}
			}
			data, chunk, err := volume.readTransferChunk("download", "/source", int64(i), 1)
			if change && i == 3 {
				if err == nil {
					t.Fatal("accepted a changed download")
				}
			} else if err != nil || string(data) != "abcd"[i:i+1] || chunk.EOF != (i == 3) {
				t.Fatalf("chunk %d = %q, eof = %v, err = %v", i, data, chunk.EOF, err)
			}
		}
		if source.stats != 2 || volume.transferRead != nil {
			t.Fatalf("expected open and EOF stats only, got %d", source.stats)
		}
	}
}

func TestWebSFTPResumeReadsOnlyMissingPrefix(t *testing.T) {
	var expected checksumChain
	for _, part := range []string{"ab", "cd", "e"} {
		expected.push(sha256.Sum256([]byte(part)))
	}
	suffix := []doneTransferChunk{
		{length: 2, sum: sha256.Sum256([]byte("cd"))},
		{length: 1, sum: sha256.Sum256([]byte("e"))},
	}
	got, err := chainReaderAt(strings.NewReader("ab"), 5, 2, suffix, nil)
	if err != nil || got != expected.hex() {
		t.Fatalf("resumed checksum = %s, error = %v", got, err)
	}
}
