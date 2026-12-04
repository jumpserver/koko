package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/exchange"
	"github.com/jumpserver/koko/pkg/i18n"
	"github.com/jumpserver/koko/pkg/srvconn"
)

type sqlPTYOwner struct {
	bridgeUSQLUser
	source atomic.Int32
}

func (u *sqlPTYOwner) ReadWithSource(b []byte) (int, int, error) {
	n, err := u.Conn.Read(b)
	return n, int(u.source.Load()), err
}

func (u *sqlPTYOwner) Write(b []byte) (int, error) { return u.Conn.Write(b) }

func useNativeSQLTestBinary(t *testing.T, binary string) {
	t.Helper()
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	// The usql child runs as nobody and must be able to traverse the PATH entry.
	dir, err := os.MkdirTemp("/tmp", "koko-usql-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Symlink(binary, filepath.Join(dir, "usql")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0711); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// Exercise the packaged CLI in a real PTY against an opt-in PostgreSQL fixture.
// All writes target a temporary table scoped to this connection.
func TestLiveNativeSQLPostgres(t *testing.T) {
	binary, path := os.Getenv("KOKO_NATIVE_USQL_BINARY"), os.Getenv("KOKO_NATIVE_PG_DSN_FILE")
	if binary == "" || path == "" {
		t.Skip("set KOKO_NATIVE_USQL_BINARY and KOKO_NATIVE_PG_DSN_FILE for a test database")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(strings.TrimSpace(string(data)))
	if err != nil || u.Scheme != "postgres" || u.User == nil || u.RawQuery != "" {
		t.Fatal("expected a test-only postgres:// URL with an explicit port and no query parameters")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal("missing PostgreSQL port")
	}
	useNativeSQLTestBinary(t, binary)
	// Load the same catalogs as a running KoKo, from the repository root.
	previous := config.GlobalConfig
	config.GlobalConfig = &config.Config{RootPath: "../.."}
	i18n.Initial()
	config.GlobalConfig = previous
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	password, _ := u.User.Password()
	conn, err := srvconn.NewUSQLConnection(srvconn.SqlSchema("postgres"), srvconn.SqlHost(u.Hostname()), srvconn.SqlPort(port),
		srvconn.SqlDBName(strings.TrimPrefix(u.Path, "/")), srvconn.SqlUsername(u.User.Username()), srvconn.SqlPassword(password),
		srvconn.SqlPtyWin(srvconn.Windows{Width: 100, Height: 25}), srvconn.SqlContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	api := setupUSQLBridge(t)
	owner, peer := net.Pipe()
	user := &sqlPTYOwner{bridgeUSQLUser: bridgeUSQLUser{Conn: owner, ctx: ctx}}
	token := &model.ConnectToken{Protocol: srvconn.ProtocolPostgresql, ExpireAt: model.ExpireInfo(time.Now().Add(time.Hour).Unix()), User: model.User{ID: "owner", Username: "owner"}}
	audit := make(chan *model.Command, 1)
	server := &Server{ID: user.ID(), UserConn: user, jmsService: api, connOpts: &ConnectionOptions{authInfo: token, i18nLang: "zh-cn"}, account: &token.Account,
		terminalConf: &model.TerminalConfig{ReplayStorage: model.ReplayConfig{TypeName: "null"}},
		commandACLs: model.CommandACLs{
			{ID: "review-delete", Action: model.ActionReview, CommandGroups: []model.CommandFilterItem{{RePattern: "^DELETE"}}},
			{ID: "no-insert", Action: model.ActionReject, CommandGroups: []model.CommandFilterItem{{RePattern: "^INSERT"}}},
			{ID: "count-warning", Action: model.ActionWarning, CommandGroups: []model.CommandFilterItem{{RePattern: "^SELECT count"}}},
			{ID: "confirm-read", Action: model.ActionNotifyAndWarn, CommandGroups: []model.CommandFilterItem{{RePattern: "^SELECT"}}},
		},
		backgroundRecorder: &CommandRecorder{queue: audit}}
	bridge := &SwitchSession{ID: server.ID, p: server, ctx: context.Background(), MaxIdleTime: 1, keepAliveTime: 60, MaxSessionTime: time.Now().Add(time.Minute)}
	done := make(chan struct{})
	go func() { defer close(done); _ = bridge.Bridge(user, conn) }()
	defer func() { _ = peer.Close(); <-done }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = peer.SetDeadline(deadline)
	}
	reader := bufio.NewReader(peer)
	// Prompts have no newline. Consume the PTY incrementally so a long run
	// of terminal redraws cannot exhaust a per-session transcript budget.
	expect := func(marker string) {
		t.Helper()
		for {
			first, err := reader.ReadByte()
			if err != nil {
				t.Fatalf("waiting for %q: %v", marker, err)
			}
			if first != marker[0] {
				continue
			}
			tail, err := reader.Peek(len(marker) - 1)
			if err != nil {
				t.Fatalf("waiting for %q: %v", marker, err)
			}
			if string(tail) == marker[1:] {
				_, _ = reader.Discard(len(tail))
				return
			}
		}
	}
	const freshPrompt = "\rpostgres=> "
	expect(freshPrompt)

	member := exchange.MetaMessage{UserId: "guest", User: "guest", TerminalId: "member-terminal", Writable: true}
	room := exchange.GetRoom(server.ID)
	if room == nil {
		t.Fatal("missing session room")
	}
	room.Broadcast(&exchange.RoomMessage{Event: exchange.ShareJoin, Meta: member})
	memberInput := func(data string) {
		room.Receive(&exchange.RoomMessage{Event: exchange.DataEvent, Body: []byte(data), Meta: member})
	}
	for _, step := range []struct {
		sql, output, actor string
		reviewKey          byte
	}{
		{"CREATE TEMP TABLE koko_audit (value int);", "succeeded", "owner", 0},
		{"INSERT INTO koko_audit\nVALUES (1);", "denied", "guest", 0},
		{"SELECT value\nFROM koko_audit;", "rows returned: 0", "guest", 0},
		{"DELETE FROM koko_audit;", "canceled", "owner", 'n'},
		{"DELETE FROM koko_audit;", "canceled", "owner", CtrlC},
		{"DELETE FROM koko_audit;", "canceled", "owner", CtrlD},
		{"DELETE FROM koko_audit;", "denied", "owner", 'Y'},
		{"SELECT count(*) FROM koko_audit;", "rows returned: 1", "owner", 0},
		{"SELECT count(*) FROM koko_audit;", "rows returned: 1", "AI", 0},
	} {
		if step.actor == "AI" {
			user.source.Store(model.CommandSourceAI)
			rule := server.MatchCommandACL(step.sql)
			server.AuthorizeAgentToolCommand(step.sql, &rule)
		}
		data := strings.ReplaceAll(step.sql, "\n", "\r") + "\r"
		switch {
		case step.reviewKey != 0:
			// Paste across multiple terminal packets. Both the same-line tail
			// and unread lines would drop the table used by the next step.
			paste := step.sql + " DROP TABLE koko_audit;\r" + strings.Repeat("DROP TABLE koko_audit;\r", 900)
			written := make(chan error, 1)
			go func() { _, err := io.WriteString(peer, paste); written <- err }()
			expect("需要复核，是否继续？[Y/N]")
			if err := <-written; err != nil {
				t.Fatal(err)
			}
			if step.reviewKey != 'n' {
				if _, err := io.WriteString(peer, "Y"); err != nil {
					t.Fatal(err)
				}
				expect("工单审核人：DBA")
				expect("可复制审核地址，通知审核人：/tickets/1")
				expect("取消按 CTRL+C 或 CTRL+D。")
				if _, err := io.WriteString(peer, "DROP TABLE koko_audit;\r"); err != nil {
					t.Fatal(err)
				}
			}
			if step.reviewKey == 'Y' {
				expect("DBA 审核拒绝")
			} else if _, err := peer.Write([]byte{step.reviewKey}); err != nil {
				t.Fatal(err)
			}
		case step.actor == "guest":
			memberInput(data)
			if strings.HasPrefix(step.sql, "SELECT") {
				expect("告警通知将发送给管理员。是否继续？[Y/N]")
				// The primary operator cannot confirm a guest's command, with their own keystroke.
				if _, err := io.WriteString(peer, "Y"); err != nil {
					t.Fatal(err)
				}
				expect("只有提交该命令的操作者才能回答此提示。")
				memberInput("y")
			}
		default:
			if _, err := io.WriteString(peer, data); err != nil {
				t.Fatal(err)
			}
		}
		// The result can arrive before usql acknowledges the next fresh
		// boundary. Wait for its rendered empty prompt before switching writers.
		expect(freshPrompt)
		select {
		case item := <-audit:
			expectedUser := token.User.String()
			if step.actor == "guest" {
				expectedUser = member.User
			}
			if step.actor == "AI" {
				expectedUser += " - AI"
			}
			if item.User != expectedUser || !strings.Contains(item.Output, step.output) || !strings.Contains(item.Input, strings.TrimSuffix(step.sql, ";")) {
				t.Fatalf("%s: unexpected audit %+v", step.actor, item)
			}
		case <-done:
			t.Fatal("database session closed before audit")
		case <-ctx.Done():
			t.Fatal("timed out waiting for", step.actor, step.sql)
		}
	}
}

// The private JSON fixture maps packaged usql schemes to test-only database URLs.
// Each configured engine must execute a read and record the rejection of a second read.
func TestLiveNativeSQLDrivers(t *testing.T) {
	binary, path := os.Getenv("KOKO_NATIVE_USQL_BINARY"), os.Getenv("KOKO_NATIVE_SQL_FIXTURES")
	if binary == "" || path == "" {
		t.Skip("set KOKO_NATIVE_USQL_BINARY and KOKO_NATIVE_SQL_FIXTURES for real test engines")
	}
	var fixtures map[string]string
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &fixtures) != nil || len(fixtures) == 0 {
		t.Fatal("expected nonempty SQL fixture file")
	}
	useNativeSQLTestBinary(t, binary)
	for scheme, raw := range fixtures {
		t.Run(scheme, func(t *testing.T) {
			query := "SELECT 1"
			protocol := scheme
			switch scheme {
			case "oracle", "oboracle", "dameng":
				query += " FROM DUAL"
				if scheme == "oboracle" {
					protocol = srvconn.ProtocolMySQL
				}
			case "db2":
				query += " FROM SYSIBM.SYSDUMMY1"
			case "oceanbase":
				protocol = srvconn.ProtocolMySQL
			case "maria":
				protocol = srvconn.ProtocolMariadb
			case "postgres":
				protocol = srvconn.ProtocolPostgresql
			case "mysql", "sqlserver", "clickhouse":
			default:
				t.Fatal("unknown usql fixture scheme")
			}
			u, err := url.Parse(raw)
			if err != nil || u.Scheme != scheme || u.User == nil || u.RawQuery != "" {
				t.Fatal("invalid database fixture URL")
			}
			port, err := strconv.Atoi(u.Port())
			if err != nil {
				t.Fatal("explicit port required")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			password, _ := u.User.Password()
			conn, err := srvconn.NewUSQLConnection(srvconn.SqlContext(ctx), srvconn.SqlSchema(scheme),
				srvconn.SqlHost(u.Hostname()), srvconn.SqlPort(port), srvconn.SqlUsername(u.User.Username()), srvconn.SqlPassword(password),
				srvconn.SqlDBName(strings.TrimPrefix(u.Path, "/")), srvconn.SqlPtyWin(srvconn.Windows{Width: 80, Height: 24}))
			if err != nil {
				t.Fatal("could not open managed test connection")
			}
			token := &model.ConnectToken{Protocol: protocol, ExpireAt: model.ExpireInfo(time.Now().Add(time.Minute).Unix())}
			records := make(chan *model.Command, 2)
			server := &Server{connOpts: &ConnectionOptions{authInfo: token}, account: &token.Account,
				commandACLs:        model.CommandACLs{{ID: "blocked", Action: model.ActionReject, CommandGroups: []model.CommandFilterItem{{RePattern: "native_blocked"}}}},
				backgroundRecorder: &CommandRecorder{queue: records}}
			controller := newDatabaseController(server)
			done := make(chan struct{})
			go func() { defer close(done); _ = conn.NativeCommandSession().Serve(ctx, controller) }()
			defer func() { cancel(); _ = conn.Close(); <-done }()
			go func() { _, _ = io.Copy(io.Discard, conn) }()
			actor := databaseActor{user: CurrentActiveUser{UserId: "owner", User: "owner"}, terminal: "test"}
			for _, step := range []struct{ sql, outcome, detail string }{
				{query + ";", "[succeeded]", "rows returned: 1"},
				{query + " /* native_blocked */;", "[denied]", ""},
				{`\dt koko_native_fixture_absent`, "[succeeded]", "rows returned: 0"},
			} {
				line := []byte(step.sql + "\r")
				if ok, _, err := controller.reserveInput(actor, line, false); !ok || err != nil {
					t.Fatal("could not reserve database input")
				}
				if _, err := conn.Write(line); err != nil {
					t.Fatal("could not write database input")
				}
				select {
				case record := <-records:
					if !strings.HasPrefix(record.Output, step.outcome) || !strings.Contains(record.Output, step.detail) || !strings.Contains(record.Output, "request_id=") || record.User != "owner" {
						t.Fatalf("unexpected command audit: %s", record.Output)
					}
				case <-done:
					t.Fatal("managed database closed without an audit")
				case <-ctx.Done():
					t.Fatal("database audit timed out")
				}
			}
		})
	}
}
