package srvconn

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver-dev/sdk-go/service"
	"github.com/pkg/sftp"
)

// Azure Blob SFTP rejects an OPEN that requests both read and write access.
type writeOnlyUploads struct{ sftp.FileWriter }

func (w writeOnlyUploads) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	if r.Pflags().Read {
		return nil, sftp.ErrSSHFxOpUnsupported
	}
	return w.FileWriter.Filewrite(r)
}

func TestWebSFTPUploadAccess(t *testing.T) {
	local, remote := net.Pipe()
	handlers := sftp.InMemHandler()
	handlers.FilePut = writeOnlyUploads{handlers.FilePut}
	server := sftp.NewRequestServer(remote, handlers)
	go server.Serve()
	defer server.Close()
	client, err := sftp.NewClientPipe(local, local)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer core.Close()
	jms, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	account := &model.PermAccount{Actions: model.Actions{{Value: model.ActionUpload}}}
	con := &SftpConn{client: client, rootDirPath: "/", token: &model.ConnectToken{}}
	asset := &AssetDir{
		jmsService: jms, user: &model.User{}, detailAsset: &model.PermAsset{},
		suMaps: map[string]*model.PermAccount{"upload": account},
	}
	asset.sftpSessions.Store(account.String(), &SftpSession{SftpConn: con, sess: &model.Session{}})
	u := &UserSftpConn{assetDir: asset}

	file, err := u.CreateWriteOnly("/upload")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("abc"), 0); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	editor, err := u.CreateEditorTemp("/editor.tmp", "/editor")
	if err != nil {
		t.Fatal(err)
	}
	editor.Close()

	stage, err := u.OpenUploadTemp("/stage", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stage.WriteAt([]byte("ab"), 0); err != nil {
		t.Fatal(err)
	}
	stage.Close()
	if _, err := u.OpenUploadTemp("/stage", true); err == nil {
		t.Fatal("recreated existing stage")
	}
	resumed, err := u.OpenUploadTemp("/stage", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.WriteAt([]byte("c"), 2); err != nil {
		t.Fatal(err)
	}
	resumed.Close()
	reader, err := u.OpenUploadReader("/stage")
	if err != nil {
		t.Fatal(err)
	}
	var data [3]byte
	if _, err := reader.ReadAt(data[:], 0); err != nil || string(data[:]) != "abc" {
		t.Fatalf("upload readback = %q, err = %v", data, err)
	}
	reader.Close()

	// The native SFTP recorder still needs a readable upload handle.
	var status *sftp.StatusError
	if _, err := u.Create("/native"); !errors.As(err, &status) || status.FxCode() != sftp.ErrSSHFxOpUnsupported {
		t.Fatalf("expected a read/write request for native SFTP, got %v", err)
	}
	if con.Ref() != 0 {
		t.Fatalf("leaked %d SFTP connection references", con.Ref())
	}
}
