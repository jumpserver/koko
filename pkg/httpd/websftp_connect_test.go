package httpd

import (
	"context"
	"testing"

	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
)

func TestTerminalSFTPRequiresMatchingFileToken(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	token := model.ConnectToken{Protocol: model.ProtocolSSH, OrgId: "org", User: model.User{ID: "user"},
		Asset:   model.Asset{ID: "asset", Address: "host", Protocols: model.Protocols{{Name: "ssh", Port: 22}, {Name: "sftp", Port: 22}}},
		Account: model.Account{BaseAccount: model.BaseAccount{ID: "account", Username: "root"}}}
	client := &srvconn.SSHClient{Cfg: &srvconn.SSHClientOptions{Username: "root", Host: "host", Port: "22"}}
	handle := registerTerminalSFTP(ctx, &token, client)
	defer terminalSFTPSessions.Delete(handle)
	file := token
	file.Id, file.Protocol = "exchanged-token", model.ProtocolSFTP
	if _, err := terminalSFTPOption(handle, &file); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*model.ConnectToken){
		func(t *model.ConnectToken) { t.User.ID = "other" },
		func(t *model.ConnectToken) { t.OrgId = "other" },
		func(t *model.ConnectToken) { t.Asset.ID = "other" },
		func(t *model.ConnectToken) { t.Account.ID = "other" },
		func(t *model.ConnectToken) { t.Account.Username = "other" },
		func(t *model.ConnectToken) { t.Gateway = &model.Gateway{ID: "other"} },
		func(t *model.ConnectToken) { t.Account.SuFrom = &model.BaseAccount{} },
	} {
		other := file
		change(&other)
		if _, err := terminalSFTPOption(handle, &other); err == nil {
			t.Fatal("unrelated file token accepted")
		}
	}
	cancel()
	if _, err := terminalSFTPOption(handle, &file); err == nil {
		t.Fatal("closed terminal accepted")
	}
	token.Account.SuFrom = &model.BaseAccount{}
	if registerTerminalSFTP(ctx, &token, client) != "" {
		t.Fatal("su session advertised a reusable file channel")
	}
}
