package srvconn

import (
	"errors"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/jumpserver/koko/sdk-go/model"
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
	defer server.Close()
	go func() { _ = server.Serve() }()
	client, err := sftp.NewClientPipe(local, local)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ad := &AssetDir{opts: folderOptions{fromType: model.LoginFromWeb}}
	conn := &SftpConn{client: client}
	const create = os.O_CREATE | os.O_EXCL
	if _, _, err := ad.openUploadFile(conn, "/denied", os.O_WRONLY, create); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("permission error was not preserved: %v", err)
	}
	if _, _, err := ad.openUploadFile(conn, "/missing", os.O_WRONLY, 0); !errors.Is(err, os.ErrNotExist) || conn.splitUploadAccess.Load() {
		t.Fatalf("failed fallback must not be cached: %v", err)
	}
	for _, path := range []string{"/first", "/cached"} {
		file, writeOnly, err := ad.openUploadFile(conn, path, os.O_WRONLY, create)
		if err != nil || !writeOnly {
			t.Fatalf("%s: writeOnly = %v, err = %v", path, writeOnly, err)
		}
		file.Close()
	}
	ad.opts.fromType = model.LoginFromSSH
	file, writeOnly, err := ad.openUploadFile(conn, "/native", os.O_WRONLY, create)
	if err != nil || !writeOnly {
		t.Fatalf("native upload should only require write access: %v", err)
	}
	file.Close()
	duplicate, _, err := ad.createUploadFile(conn, "/native", false)
	if err != nil {
		t.Fatal(err)
	}
	defer duplicate.Close()
	if !strings.HasPrefix(duplicate.Name(), "/native_duplicate_") {
		t.Fatalf("reopened an existing upload: %s", duplicate.Name())
	}
}
