package httpd

import (
	"archive/zip"
	"bytes"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/httpd/ws"
)

type archiveTestInfo struct {
	name string
	mode os.FileMode
}

func (i archiveTestInfo) Name() string       { return i.name }
func (i archiveTestInfo) Size() int64        { return 0 }
func (i archiveTestInfo) Mode() os.FileMode  { return i.mode }
func (i archiveTestInfo) ModTime() time.Time { return time.Time{} }
func (i archiveTestInfo) IsDir() bool        { return i.mode.IsDir() }
func (i archiveTestInfo) Sys() any           { return nil }

// archiveTestFS holds folders only, so the test needs no remote file handles.
type archiveTestFS struct{ sftpFileSystem }

func (archiveTestFS) ReadDir(name string) ([]os.FileInfo, error) {
	if name == "/home/a" {
		return []os.FileInfo{
			archiveTestInfo{".empty", os.ModeDir},
			archiveTestInfo{"pipe", os.ModeNamedPipe},
		}, nil
	}
	return nil, nil
}

func (archiveTestFS) Stat(name string) (os.FileInfo, error) {
	return archiveTestInfo{path.Base(name), os.ModeDir}, nil
}

func TestWebSFTPStreamArchive(t *testing.T) {
	responses := make(chan *Message, 16)
	handler := newWebSFTP(&UserWebsocket{
		conn:           ws.NewSocket(nil, httptest.NewRequest("GET", "/", nil)),
		messageChannel: responses,
		done:           make(chan struct{}),
	})
	handler.volume = newSFTPVolume(archiveTestFS{}, nil)
	writer := &sftpChunkWriter{h: handler, response: &Message{}, buf: make([]byte, 0, 64)}

	name, err := handler.volume.WriteArchive(writer, []string{"/home/a", "/home/b"}, false)
	if err != nil || writer.Flush() != nil || !strings.HasPrefix(name, "home-") {
		t.Fatalf("archive %q failed: %v", name, err)
	}
	var archive bytes.Buffer
	for len(responses) > 0 {
		msg := <-responses
		if msg.Type != SFTPBinary || len(msg.Raw) > 64 {
			t.Fatalf("unexpected frame %s of %d bytes", msg.Type, len(msg.Raw))
		}
		archive.Write(msg.Raw)
	}
	reader, err := zip.NewReader(bytes.NewReader(archive.Bytes()), int64(archive.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, file := range reader.File {
		names = append(names, file.Name)
	}
	if got := strings.Join(names, ","); got != "a/,a/.empty/,b/" {
		t.Fatalf("archive entries = %s", got)
	}

	if _, err := handler.volume.WriteArchive(writer, []string{"/x/a", "/y/a"}, false); err == nil {
		t.Fatal("duplicate top-level names must be rejected")
	}
}
