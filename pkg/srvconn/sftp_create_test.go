package srvconn

import (
	"errors"
	"net"
	"os"
	"testing"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/pkg/sftp"
)

type splitUploadServer struct{ sftp.FileWriter }

// Only combined READ and WRITE requests go through OpenFile.
func (splitUploadServer) OpenFile(r *sftp.Request) (sftp.WriterAtReaderAt, error) {
	if r.Filepath == "/denied" || r.Filepath == "/cached" {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	return nil, sftp.ErrSSHFxOpUnsupported
}

func TestWebSFTPUploadFallback(t *testing.T) {
	local, remote := net.Pipe()
	handlers := sftp.InMemHandler()
	handlers.FilePut = splitUploadServer{handlers.FilePut}
	server := sftp.NewRequestServer(remote, handlers)
	defer func() { _ = server.Close() }()
	go func() { _ = server.Serve() }()
	client, err := sftp.NewClientPipe(local, local)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()

	conn := &SftpConn{client: client}
	if _, err := conn.createUploadFile("/denied", model.LoginFromWeb); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("permission error was not preserved: %v", err)
	}
	if _, err := conn.createUploadFile("/missing/file", model.LoginFromWeb); err == nil || conn.writeOnlyUpload.Load() {
		t.Fatalf("failed fallback must not be cached: %v", err)
	}
	for _, path := range []string{"/first", "/cached"} {
		file, err := conn.createUploadFile(path, model.LoginFromWeb)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if _, err := file.WriteAt([]byte("upload"), 0); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.createUploadFile("/native", model.LoginFromSSH); err == nil {
		t.Fatal("native SFTP requires a readable upload handle")
	}
}
