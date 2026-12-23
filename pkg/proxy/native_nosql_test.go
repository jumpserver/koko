package proxy

import (
	"context"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
)

func TestDatabaseBridgeRequiresNativeControl(t *testing.T) {
	for _, protocol := range srvconn.SupportedDBProtocols() {
		bridge := SwitchSession{p: &Server{connOpts: &ConnectionOptions{authInfo: &model.ConnectToken{Protocol: protocol}}}}
		for _, conn := range []srvconn.ServerConnection{nil, &srvconn.USQLConn{}} {
			if err := bridge.Bridge(nil, conn); err == nil || !strings.Contains(err.Error(), "command control is unavailable") {
				t.Fatalf("%s accepted a connection without native command control: %v", protocol, err)
			}
		}
	}
}

// Run the same routes as the Web terminal. All submissions are read-only.
func TestLiveNativeNoSQLBridge(t *testing.T) {
	binary := os.Getenv("USQL_NOSQL_TEST_BINARY")
	if binary == "" {
		t.Skip("set USQL_NOSQL_TEST_BINARY and the private test DSN files")
	}
	if filepath.Base(binary) != "usql" {
		t.Fatal("the packaged binary must be named usql")
	}
	t.Setenv("PATH", filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct {
		protocol, dsn, command, pattern string
		records                         int
	}{
		{srvconn.ProtocolRedis, "USQL_REDIS_TEST_DSN_FILE", "ECHO audit-marker", "^ECHO", 1},
		{srvconn.ProtocolMongoDB, "USQL_MONGODB_TEST_DSN_FILE", `db.runCommand({["pi"+"ng"]:1,comment:"audit-"+"marker"})`, "\"comment\":\"audit-marker\"", 2},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			path := os.Getenv(tc.dsn)
			if path == "" {
				t.Skip("missing test DSN")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(strings.TrimSpace(string(data)))
			if err != nil || u.User == nil {
				t.Fatal("invalid test DSN")
			}
			port, err := strconv.Atoi(u.Port())
			if err != nil {
				t.Fatal("test DSN requires an explicit port")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			owner, peer := net.Pipe()
			defer peer.Close()
			user := &bridgeUSQLUser{Conn: owner, ctx: ctx}
			password, _ := u.User.Password()
			proto := model.Protocol{Name: tc.protocol, Port: port}
			token := &model.ConnectToken{Protocol: tc.protocol, ExpireAt: model.ExpireInfo(time.Now().Add(time.Hour).Unix()), User: model.User{ID: "operator", Username: "operator"},
				Asset:    model.Asset{Address: u.Hostname(), Protocols: []model.Protocol{proto}, SpecInfo: model.SpecInfo{DBName: strings.TrimPrefix(u.Path, "/")}},
				Platform: model.Platform{Protocols: model.PlatformProtocols{{Protocol: proto, Setting: map[string]any{"auth_username": true, "auth_source": u.Query().Get("authSource")}}}},
				Account:  model.Account{BaseAccount: model.BaseAccount{Username: u.User.Username(), Secret: password}}}
			audit := make(chan *model.Command, tc.records)
			server := &Server{ID: user.ID(), UserConn: user, jmsService: setupUSQLBridge(t), connOpts: &ConnectionOptions{authInfo: token}, account: &token.Account,
				terminalConf:       &model.TerminalConfig{ReplayStorage: model.ReplayConfig{TypeName: "null"}},
				commandACLs:        model.CommandACLs{{ID: "deny-operation", Action: model.ActionReject, CommandGroups: []model.CommandFilterItem{{RePattern: tc.pattern}}}},
				backgroundRecorder: &CommandRecorder{queue: audit}}
			conn, err := server.getServerConn(nil)
			if err != nil {
				t.Fatal("native NoSQL connection failed", err)
			}
			bridge := &SwitchSession{ID: server.ID, p: server, ctx: context.Background(), MaxIdleTime: 1, keepAliveTime: 60, MaxSessionTime: time.Now().Add(time.Minute)}
			done := make(chan struct{})
			go func() { defer close(done); _ = bridge.Bridge(user, conn) }()
			defer func() { cancel(); _ = peer.Close(); <-done }()
			if deadline, ok := ctx.Deadline(); ok {
				_ = peer.SetWriteDeadline(deadline)
			}
			if _, err := io.WriteString(peer, tc.command+"\r"); err != nil {
				t.Fatal(err)
			}
			for i := range tc.records {
				select {
				case item := <-audit:
					want := "denied"
					if i > 0 {
						want = "failed"
					}
					if !strings.Contains(item.Output, want) || !strings.Contains(item.User, "operator") {
						t.Fatalf("unexpected audit identity or outcome: %q %q", item.User, item.Output)
					}
					if i == 0 && (item.CmdFilterAclId != "deny-operation" || tc.protocol == srvconn.ProtocolMongoDB && strings.Contains(item.Input, "audit-marker")) {
						t.Fatal("missing restrictive rule or computed argument persisted")
					}
				case <-ctx.Done():
					t.Fatal("timed out waiting for the database command record")
				case <-done:
					t.Fatal("terminal closed before the audit was recorded")
				}
			}
		})
	}
}
