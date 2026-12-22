package httpd

import (
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"runtime"
	"testing"
	"testing/synctest"

	"github.com/pkg/sftp"

	"github.com/jumpserver/koko/pkg/httpd/ws"
	"github.com/jumpserver/koko/pkg/srvconn"
)

type transferWriteTestFS struct{ sftpFileSystem }

func (transferWriteTestFS) CheckUploadSize(string, int64) error { return nil }

// The server publishes the stage only after CLOSE and rejects overlapping reads.
type exclusiveUploadFS struct {
	transferWriteTestFS
	client *sftp.Client
	writer *sftp.File
}

func (fs exclusiveUploadFS) Stat(path string) (os.FileInfo, error) {
	if _, err := fs.writer.Stat(); !errors.Is(err, os.ErrClosed) {
		return nil, os.ErrNotExist
	}
	return fs.client.Stat(path)
}

func (fs exclusiveUploadFS) OpenUploadReader(path string) (*srvconn.SftpFile, error) {
	if _, err := fs.writer.Stat(); !errors.Is(err, os.ErrClosed) {
		return nil, sftp.ErrSSHFxOpUnsupported
	}
	f, err := fs.client.Open(path)
	return &srvconn.SftpFile{File: f}, err
}

func TestWebSFTPRetryDuringWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, remote := net.Pipe()
		server := sftp.NewRequestServer(remote, sftp.InMemHandler())
		go server.Serve()
		defer server.Close()
		client, err := sftp.NewClientPipe(local, local)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		stage, _ := transferStagePath("/upload", "retry")
		file, err := client.OpenFile(stage, os.O_CREATE|os.O_WRONLY)
		if err != nil {
			t.Fatal(err)
		}
		volume := newSFTPVolume(exclusiveUploadFS{client: client, writer: file}, nil)
		volume.cacheWriteLocked("retry", stage, &srvconn.SftpFile{File: file, AzureBlob: true}, 0)
		prepare := func(data []byte) sftpTransferWrite {
			write, err := volume.prepareTransferWrite("retry", "/upload", 2, 0, sha256Hex(data), data)
			if err != nil {
				t.Fatal(err)
			}
			return write
		}
		first := prepare([]byte("a"))
		same := prepare([]byte("a"))
		conflict := prepare([]byte("b"))
		go func() {
			result, err := same()
			if err != nil || !result.Duplicate || result.CommittedBytes != 1 {
				t.Errorf("duplicate = %+v, err = %v", result, err)
			}
		}()
		synctest.Wait()
		if _, err := first(); err != nil {
			t.Fatal(err)
		}
		status, err := volume.transferStatus("retry", "/upload", 2)
		if err != nil || status.CommittedBytes != 1 {
			t.Fatalf("status = %+v, err = %v", status, err)
		}
		if _, err := conflict(); err == nil || err.Error() != "file transfer duplicate chunk does not match" {
			t.Fatalf("conflicting retry = %v", err)
		}
		synctest.Wait()
	})
}

type disconnectTestFS struct {
	transferWriteTestFS
	file    *os.File
	flushed bool
}

func (fs *disconnectTestFS) Close() {
	_, err := fs.file.Stat()
	fs.flushed = errors.Is(err, os.ErrClosed)
}

func TestWebSFTPDisconnectFlushesStage(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "stage")
	if err != nil {
		t.Fatal(err)
	}
	fs := &disconnectTestFS{file: file}
	volume := newSFTPVolume(fs, nil)
	stage, _ := transferStagePath("/upload", "resume")
	volume.transferWrite = newCachedTransferFile("resume", stage, file, 1)
	volume.azureWrite.Store(true)
	status, err := volume.transferStatus("resume", "/upload", 2)
	if err != nil || status.CommittedBytes != 1 {
		t.Fatalf("status = %+v, err = %v", status, err)
	}
	volume.Close()
	if !fs.flushed {
		t.Fatal("connection closed before the staged file")
	}
}

func TestWebSFTPTransferCloseError(t *testing.T) {
	stage, _ := transferStagePath("/upload", "fail")
	for _, command := range []string{"commit", "pause"} {
		t.Run(command, func(t *testing.T) {
			file, err := os.CreateTemp(t.TempDir(), "stage")
			if err != nil {
				t.Fatal(err)
			}
			file.Close() // Force the pending CLOSE to fail.
			volume := newSFTPVolume(transferWriteTestFS{}, nil)
			volume.transferWrite = newCachedTransferFile("fail", stage, file, 0)
			volume.azureWrite.Store(true)
			if command == "commit" {
				_, err = volume.commitTransfer("fail", "/upload", 0, 1, "", "ask")
			} else {
				_, err = volume.cancelTransfer("fail", "/upload", false)
			}
			if !errors.Is(err, os.ErrClosed) {
				t.Fatalf("did not return CLOSE failure: %v", err)
			}
		})
	}
}

func TestWebSFTPDisconnectBeforeWorkerStarts(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "stage")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		volume := newSFTPVolume(&disconnectTestFS{file: file}, nil)
		stage, _ := transferStagePath("/upload", "late")
		volume.transferWrite = newCachedTransferFile("late", stage, file, 0)
		volume.azureWrite.Store(true)
		data := []byte("a")
		write, err := volume.prepareTransferWrite("late", "/upload", 1, 0, sha256Hex(data), data)
		if err != nil {
			t.Fatal(err)
		}
		volume.Close()
		if _, err := write(); err == nil {
			t.Fatal("late write succeeded after disconnect")
		}
	})
}

func TestWebSFTPSwitchToAzure(t *testing.T) {
	volume := newSFTPVolume(transferWriteTestFS{}, nil)
	old, err := os.CreateTemp(t.TempDir(), "plain")
	if err != nil {
		t.Fatal(err)
	}
	stage, _ := transferStagePath("/plain", "first")
	volume.cacheWriteLocked("first", stage, old, 0)
	data := []byte("a")
	write, err := volume.prepareTransferWrite("first", "/plain", 1, 0, sha256Hex(data), data)
	if err != nil {
		t.Fatal(err)
	}
	next, err := os.CreateTemp(t.TempDir(), "azure")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	volume.cacheWriteLocked("next", "/azure", next, 0)
	volume.azureWrite.Store(true)
	if _, err := write(); err == nil || !volume.azureWrite.Load() {
		t.Fatal("a late write from the previous upload affected the Azure writer")
	}
}

func TestWebSFTPTransferWriteOrder(t *testing.T) {
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)
	for _, transport := range []string{"json", "binary"} {
		t.Run(transport, func(t *testing.T) {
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
			volume.transferWrite = newCachedTransferFile(transferID, stage, file, 0)
			responses := make(chan *Message, 2)
			handler := newWebSFTP(&UserWebsocket{
				conn:           ws.NewSocket(nil, httptest.NewRequest("GET", "/", nil)),
				messageChannel: responses,
				done:           make(chan struct{}),
			})
			handler.volume = volume
			close(handler.ready)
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
				if transport == "binary" {
					frame, err := encodeSftpBinaryFrame(&messages[index])
					if err != nil {
						t.Fatal(err)
					}
					messages[index] = Message{Type: TerminalBinary, Raw: frame}
				}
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
			checksum, err := chainReaderAt(file, 2, 1)
			if err != nil || checksum != volume.transferWrite.chain.hex() {
				t.Fatalf("upload checksum differs from stored bytes: %v", err)
			}
		})
	}
}

func TestPrepareTransferWriteValidation(t *testing.T) {
	const transferID, target = "validation", "/upload"
	stage, err := transferStagePath(target, transferID)
	if err != nil {
		t.Fatal(err)
	}
	volume := newSFTPVolume(transferWriteTestFS{}, nil)
	volume.transferWrite = newCachedTransferFile(transferID, stage, nil, 0)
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
}
