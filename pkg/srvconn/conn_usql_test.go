package srvconn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jumpserver/koko/internal/usqltls"
	"github.com/jumpserver/koko/pkg/localcommand"
)

func usqlTestBinDir(t *testing.T) string {
	t.Helper()
	// The child running as nobody needs to traverse this directory.
	bin, err := os.MkdirTemp("/tmp", "koko-usql-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(bin) })
	if err := os.Chmod(bin, 0711); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return bin
}

func TestUSQLSessionWorkDir(t *testing.T) {
	cred, err := usqlCredential()
	if err != nil {
		t.Fatal(err)
	}
	if cred != nil && os.Geteuid() != 0 {
		t.Skip("requires permission to start a process as nobody")
	}
	const script = `#!/bin/sh
set -e
test . -ef "$TMPDIR"
echo ready > marker
echo "$TMPDIR"
read -r line
`
	if err := os.WriteFile(filepath.Join(usqlTestBinDir(t), "usql"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	start := func() (*localcommand.LocalCommand, string) {
		t.Helper()
		cmd, err := (&sqlOption{}).launchUSQL(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Close() })
		line, err := bufio.NewReader(cmd).ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		dir := strings.TrimSpace(line)
		fi, err := os.Stat(dir)
		if err != nil || fi.Mode().Perm() != 0700 || filepath.Dir(dir) != "/tmp" {
			t.Fatalf("invalid session workdir %q: %v", dir, err)
		}
		uid := uint32(os.Geteuid())
		if cred != nil {
			uid = cred.Uid
		}
		if fi.Sys().(*syscall.Stat_t).Uid != uid {
			t.Fatal("session workdir is not owned by the client")
		}
		return cmd, dir
	}
	first, a := start()
	second, b := start()
	if a == b {
		t.Fatal("sessions share a working directory")
	}
	if _, err := first.Write([]byte("exit\n")); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		if _, err := os.Lstat(a); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session directory still exists after child exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(b); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(b); !os.IsNotExist(err) {
		t.Fatal("Close returned before cleaning up the session directory", err)
	}
}

func TestPrepareUSQL(t *testing.T) {
	opt := &sqlOption{Schema: "postgres", UseSSL: true, CaCert: "session CA", ClientCert: "session cert", CertKey: "session key"}
	p, err := opt.prepareUSQL(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.closeTLS()
	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Fatal(err)
	}
	uid, gid := uint32(os.Geteuid()), uint32(os.Getegid())
	if cred := p.credential; cred != nil {
		uid, gid = cred.Uid, cred.Gid
		if cred.NoSetGroups || len(cred.Groups) != 0 {
			t.Fatal("usql would inherit supplementary groups")
		}
	}
	wantUID, uidErr := nobodyID(nobody.Uid)
	wantGID, gidErr := nobodyID(nobody.Gid)
	if uidErr != nil || gidErr != nil || uid != wantUID || gid != wantGID {
		t.Fatal("usql must run as nobody")
	}
	if len(p.extraFiles) != 1 || !slices.Contains(p.env, usqltls.Env+"=3") {
		t.Fatal("missing session TLS pipe")
	}
	var material usqltls.Material
	if err := json.NewDecoder(p.extraFiles[0]).Decode(&material); err != nil || material != opt.tlsMaterial() {
		t.Fatal("session TLS material did not arrive through the inherited descriptor")
	}
}

func TestUSQLInheritedFiles(t *testing.T) {
	const childEnv = "KOKO_TEST_USQL_EXPECT_CA"
	if ca, child := os.LookupEnv(childEnv); child {
		if err := usqltls.Load(); err != nil {
			t.Fatal(err)
		}
		if usqltls.Current().CA != ca {
			t.Fatal("child did not receive the expected TLS material")
		}
		return
	}
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var files usqlFiles
	if files.add(file) != 3 || files.add(file) != 4 {
		t.Fatal("incorrect child descriptor allocation")
	}
	for _, ca := range []string{"", "session CA"} {
		opt := &sqlOption{UseSSL: ca != "", CaCert: ca}
		p, err := opt.prepareUSQL(files, childEnv+"="+ca)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.extraFiles) < 2 || !slices.Equal(p.extraFiles[:2], files) {
			t.Fatal("existing descriptors were replaced")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUSQLInheritedFiles$")
		cmd.ExtraFiles, cmd.Env = p.extraFiles, p.env
		out, err := cmd.CombinedOutput()
		cancel()
		p.closeTLS()
		if err != nil {
			t.Fatalf("child: %v\n%s", err, out)
		}
	}
	if _, err := file.Stat(); err != nil {
		t.Fatal("launcher closed a caller-owned descriptor", err)
	}
}

func TestUSQLMySQLCompatibleTLS(t *testing.T) {
	for _, schema := range []string{"mysql", "maria", "mariadb"} {
		t.Run(schema, func(t *testing.T) {
			for _, useSSL := range []bool{false, true} {
				args, err := (&sqlOption{Schema: schema, Host: "127.0.0.1", Port: 3306,
					UseSSL: useSSL, CaCert: "test CA", ClientCert: "test client certificate", CertKey: "test client key"}).USQLCommandArgs()
				if err != nil {
					t.Fatal(err)
				}
				dsn, err := url.Parse(args[0])
				if err != nil {
					t.Fatal(err)
				}
				params := dsn.Query()
				if !useSSL {
					if len(params) != 1 || params.Get("tls") != "false" {
						t.Fatal("TLS-disabled MySQL must explicitly disable TLS without certificate settings")
					}
					continue
				}
				if params.Get("tls") != "custom" {
					t.Fatal("TLS-enabled connection must select the custom TLS configuration")
				}
				if params.Get("ssl-ca") != usqltls.CAFile || params.Get("ssl-cert") != usqltls.CertFile || params.Get("ssl-key") != usqltls.KeyFile {
					t.Fatal("missing managed TLS references")
				}
			}
		})
	}
}

func TestUSQLPostgresTLSAndGateway(t *testing.T) {
	for _, mode := range []string{"", "require", "verify-ca", "verify-full", "prefer"} {
		opt := &sqlOption{Schema: "postgres", Host: "127.0.0.1", ServerName: "database.example",
			Port: 15432, UseSSL: true, SqlPgSSLMode: mode, CaCert: "CA", ClientCert: "cert", CertKey: "key"}
		args, err := opt.USQLCommandArgs()
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(args[0])
		if err != nil {
			t.Fatal(err)
		}
		if mode == "" {
			mode = "verify-full"
		}
		if u.Hostname() != opt.ServerName || u.Port() != "15432" || u.Query().Get("hostaddr") != opt.Host || u.Query().Get("sslmode") != mode {
			t.Fatal("gateway dial address must not replace the verified database identity or SSL mode")
		}
		if u.Query().Get("sslrootcert") != usqltls.CAFile || u.Query().Get("sslcert") != usqltls.CertFile || u.Query().Get("sslkey") != usqltls.KeyFile {
			t.Fatal("PostgreSQL must use session TLS material")
		}
	}
	opt := &sqlOption{Schema: "postgres", Host: "localhost", Port: 5432}
	args, err := opt.USQLCommandArgs()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(args[0])
	if u.Query().Get("sslmode") != "disable" {
		t.Fatal("managed plaintext mode must not inherit libpq's SSL defaults")
	}
	opt.UseSSL, opt.SqlPgSSLMode = true, "unknown"
	if _, err := opt.USQLCommandArgs(); err == nil {
		t.Fatal("invalid SSL mode accepted")
	}
}

func TestUSQLUsesOneSuppliedPasswordAttempt(t *testing.T) {
	args, err := (&sqlOption{Schema: "dameng", Host: "127.0.0.1", Port: 5236,
		Username: "test", Password: "wrong-password"}).USQLCommandArgs()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, "--no-password") {
		t.Fatal("usql may recursively prompt for passwords beyond the connection attempt limit")
	}
}

func TestUSQLDB2ConnectionArgs(t *testing.T) {
	for _, useSSL := range []bool{false, true} {
		opt := &sqlOption{Schema: "db2", Host: "2001:db8::1", Port: 50000,
			Username: "user@tenant", Password: "p@ss:/?#%", DBName: "TESTDB",
			UseSSL: useSSL, ServerName: "db2.example.test", CaCert: "test CA",
			ClientCert: "test client certificate", CertKey: "test client key"}
		args, err := opt.USQLCommandArgs()
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(args[0])
		if err != nil {
			t.Fatal(err)
		}
		password, _ := u.User.Password()
		if u.Scheme != "db2" || u.Hostname() != opt.Host || u.Port() != "50000" ||
			u.Path != "/TESTDB" || u.User.Username() != opt.Username || password != opt.Password {
			t.Fatal("Db2 endpoint, database or credentials were not preserved")
		}
		if !slices.Contains(args, "--no-password") || !slices.Contains(args, "--variable=PROMPT1=db2%R%#") {
			t.Fatal("Db2 must use the audited prompt and supplied-password behavior")
		}
		q := u.Query()
		if !useSSL {
			if len(q) != 0 {
				t.Fatal("TLS options leaked into a non-TLS connection")
			}
			continue
		}
		if q.Get("ssl") != "true" || q.Get("ssl-server-name") != opt.ServerName {
			t.Fatal("Db2 TLS must verify the original asset hostname through a gateway")
		}
		if q.Get("ssl-ca") != usqltls.CAFile || q.Get("ssl-cert") != usqltls.CertFile || q.Get("ssl-key") != usqltls.KeyFile {
			t.Fatal("Db2 must use session TLS material")
		}
	}
	if _, err := (&sqlOption{Schema: "db2", DBName: " "}).USQLCommandArgs(); err == nil {
		t.Fatal("Db2 without a database must fail before launching usql")
	}
}

func TestUSQLCloseUnblocksPTYWrite(t *testing.T) {
	command, err := localcommand.New("/bin/sh", []string{
		"-c", "stty raw -echo && printf READY && exec /bin/sleep 30",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer command.Close()
	if err = command.SetWinSize(80, 24); err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	go func() { _, err := io.ReadFull(command, make([]byte, 5)); ready <- err }()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PTY did not become ready")
	}
	written := make(chan error, 1)
	go func() { _, err := command.Write(bytes.Repeat([]byte("x"), 1024*1024)); written <- err }()
	select {
	case err := <-written:
		t.Fatalf("PTY write did not block: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	conn := &USQLConn{LocalCommand: command}
	closed := make(chan error, 1)
	go func() { closed <- conn.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("USQL close blocked behind the pending PTY write")
	}
	select {
	case err := <-written:
		if err == nil {
			t.Fatal("blocked PTY write succeeded after USQL close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("USQL close did not unblock the PTY write")
	}
}
