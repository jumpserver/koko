package srvconn

import (
	"bufio"
	"context"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver/koko/internal/usqltls"
	"github.com/jumpserver/koko/pkg/commandcontrol"
)

func TestNativeNoSQLArgs(t *testing.T) {
	opt := &sqlOption{Host: "2001:db8::1", Port: 27017, DBName: "audit", Username: "user@tenant", Password: "never-in-argv",
		AuthSource: "admin", UseSSL: true, ConnectionOptions: "tlsCertificateKeyFilePassword=test-key-passphrase", CaCert: "ca", CertKey: "client", ProxyURL: "http://127.0.0.1:18080"}
	args := opt.MongoDBCommandArgs()
	u, err := url.Parse(args[0])
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "mongodb" || u.Hostname() != opt.Host || u.Path != "/audit" || u.User.Username() != opt.Username ||
		u.Query().Get("authSource") != "admin" || u.Query().Get("proxy") != opt.ProxyURL || u.Query().Get("tls") != "true" {
		t.Fatal("MongoDB endpoint, authentication, TLS or proxy changed")
	}
	if strings.Contains(args[0], "test-key-passphrase") || opt.tlsMaterial().KeyPassword != "test-key-passphrase" {
		t.Fatal("MongoDB key passphrase must be carried with TLS material")
	}
	if _, present := u.User.Password(); present {
		t.Fatal("password must be supplied through the PTY")
	}
	if strings.Contains(strings.Join(args, " "), opt.Password) || !slices.Contains(args, "--password") {
		t.Fatal("password leaked in argv or login prompt was not requested")
	}
	opt.Password = ""
	args = opt.MongoDBCommandArgs()
	u, _ = url.Parse(args[0])
	if password, present := u.User.Password(); !present || password != "" || !slices.Contains(args, "--no-password") {
		t.Fatal("empty password should not open a separate prompt")
	}
}

type noSQLPTYPolicy struct {
	denied chan commandcontrol.Request
}

func (noSQLPTYPolicy) Ready(context.Context, bool, uint64) error { return nil }
func (p noSQLPTYPolicy) Authorize(_ context.Context, r commandcontrol.Request) (commandcontrol.Decision, error) {
	action := commandcontrol.Allow
	if (r.Kind == commandcontrol.KindRedis || r.Kind == commandcontrol.KindMongoOperation) && strings.Contains(r.Command, "koko-deny-marker") {
		action = commandcontrol.Deny
		p.denied <- r
	}
	return commandcontrol.Decision{ID: r.ID, Action: action}, nil
}
func (noSQLPTYPolicy) Report(context.Context, commandcontrol.Result) error { return nil }

func TestLiveNativeNoSQLPTY(t *testing.T) {
	binary := os.Getenv("USQL_NOSQL_TEST_BINARY")
	if binary == "" {
		t.Skip("set USQL_NOSQL_TEST_BINARY and test-only MongoDB/Redis DSN files")
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binary, filepath.Join(usqlTestBinDir(t), "usql")); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, variable, command, want, echo, suffix string }{
		{"MongoDB", "USQL_MONGODB_TEST_DSN_FILE", `db.runCommand(EJSON.deserialize({"ping":1},{"relaxed":false}))`, `"ok"`, "print('", "')"},
		{"Redis", "USQL_REDIS_TEST_DSN_FILE", "PING", "PONG", "ECHO '", "'"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := os.Getenv(test.variable)
			if path == "" {
				t.Skip("missing test DSN file")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal("invalid test DSN")
			}
			port, _ := strconv.Atoi(u.Port())
			password, _ := u.User.Password()
			opts := []SqlOption{SqlHost(u.Hostname()), SqlPort(port), SqlUsername(u.User.Username()), SqlPassword(password), SqlDBName(strings.TrimPrefix(u.Path, "/")), SqlAuthSource(u.Query().Get("authSource")), SqlPtyWin(Windows{Width: 120, Height: 24})}
			q := u.Query()
			if u.Scheme == "rediss" || q.Get("tls") == "true" {
				read := func(key string) string {
					if q.Get(key) == "" {
						return ""
					}
					data, err := os.ReadFile(q.Get(key))
					if err != nil {
						t.Fatal(err)
					}
					return string(data)
				}
				opts = append(opts, SqlUseSSL(true), SqlServerName(u.Hostname()))
				if test.name == "MongoDB" {
					opts = append(opts, SqlCaCert(read("tlsCAFile")), SqlCertKey(read("tlsCertificateKeyFile")))
				} else {
					opts = append(opts, SqlCaCert(read("tls-ca")), SqlClientCert(read("tls-cert")), SqlCertKey(read("tls-key")))
				}
			}
			var conn interface {
				ServerConnection
				NativeCommandSession() *commandcontrol.Session
			}
			if test.name == "MongoDB" {
				conn, err = NewMongoDBConnection(opts...)
			} else {
				conn, err = NewRedisConnection(opts...)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			policy := noSQLPTYPolicy{denied: make(chan commandcontrol.Request, 1)}
			go func() { _ = conn.NativeCommandSession().Serve(t.Context(), policy) }()
			reader := bufio.NewReader(conn)
			readUntil := func(want string) string {
				t.Helper()
				var output strings.Builder
				done := make(chan error, 1)
				go func() {
					for output.Len() < 64*1024 {
						b, err := reader.ReadByte()
						if err != nil {
							done <- err
							return
						}
						output.WriteByte(b)
						if strings.Contains(output.String(), "Enter password:") {
							done <- io.ErrNoProgress
							return
						}
						if password != "" && strings.Contains(output.String(), password) {
							done <- io.ErrUnexpectedEOF
							return
						}
						if strings.Contains(output.String(), want) {
							done <- nil
							return
						}
					}
					done <- io.ErrShortBuffer
				}()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("PTY output/credential check failed: %v", err)
					}
				case <-time.After(8 * time.Second):
					_ = conn.Close()
					t.Fatal("PTY prompt/output timed out")
				}
				return output.String()
			}
			write := func(input string) {
				t.Helper()
				if _, err := conn.Write([]byte(input)); err != nil {
					t.Fatal(err)
				}
			}
			// The native password exchange must preserve the complete first prompt.
			prompt := "mongodb:" + strings.TrimPrefix(u.Path, "/") + "> "
			if test.name == "Redis" {
				prompt = "redis:" + u.Host + "[" + strings.TrimPrefix(u.Path, "/") + "]> "
			}
			if output := readUntil("> "); !strings.Contains(output, prompt) {
				t.Fatal("initial shell prompt was truncated")
			}
			write(test.command + "\r")
			readUntil(test.want)
			readUntil("> ")
			denied := "ECHO koko-deny-marker"
			if test.name == "MongoDB" {
				denied = `db.runCommand({["pi"+"ng"]:1,comment:"koko-deny-marker"})`
			}
			write(denied + "\r")
			readUntil("command authorization denied")
			readUntil("> ")
			select {
			case req := <-policy.denied:
				if test.name == "MongoDB" && (req.ParentID == 0 || req.Raw != "ping") {
					t.Fatal("computed MongoDB operation not authorized inside its submitted script")
				}
			default:
				t.Fatal("denied command did not reach native policy")
			}
			for _, marker := range []string{"tapd-first", "tapd-second"} {
				write(test.echo + marker + test.suffix + "\r")
				readUntil("\r\n" + marker + "\r\n")
				readUntil("> ")
			}
			// Up recalls history; left/right move within it rather than changing
			// entries. Backspace and insertion must edit the recalled command.
			write("\x1b[A" + strings.Repeat("\x1b[D", len(test.suffix)+1) + "\x1b[C\x7fD")
			if output := readUntil(test.echo + "tapd-seconD" + test.suffix); strings.Contains(output, "\n") {
				t.Fatal("history repaint introduced a newline")
			}
			write("\r")
			readUntil("\r\ntapd-seconD\r\n")
			readUntil("> ")
			write("\x1b[A\x1b[A\x1b[B\r")
			readUntil("\r\ntapd-seconD\r\n")
			readUntil("> ")
		})
	}
}

func TestNativeRedisArgs(t *testing.T) {
	opt := &sqlOption{Host: "2001:db8::2", Port: 6380, DBName: "0", Username: "default", Password: "never-in-argv",
		ClusterMode: true, UseSSL: true, CaCert: "ca", ClientCert: "cert", CertKey: "key", ServerName: "redis.example"}
	args := opt.RedisCommandArgs()
	u, err := url.Parse(args[0])
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme != "rediss" || u.Hostname() != opt.Host || u.Path != "/0" || q.Get("cluster") != "true" ||
		q.Get("tls-ca") != usqltls.CAFile || q.Get("tls-cert") != usqltls.CertFile || q.Get("tls-key") != usqltls.KeyFile || q.Get("tls-server-name") != opt.ServerName {
		t.Fatal("Redis endpoint, Cluster or TLS configuration changed")
	}
	if strings.Contains(strings.Join(args, " "), opt.Password) || !slices.Contains(args, "--password") || !slices.Contains(args, "--no-init") {
		t.Fatal("Redis must use protected PTY login and suppress local initialization")
	}
}
