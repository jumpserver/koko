package srvconn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jumpserver/koko/sdk-go/model"

	"github.com/jumpserver/koko/internal/usqltls"
	"github.com/jumpserver/koko/pkg/commandcontrol"
	"github.com/jumpserver/koko/pkg/localcommand"
	"github.com/jumpserver/koko/pkg/logger"
)

var (
	_ ServerConnection = (*USQLConn)(nil)
)

func NewUSQLConnection(opts ...SqlOption) (*USQLConn, error) {
	opt := &sqlOption{}
	for _, setter := range opts {
		setter(opt)
	}
	args, err := opt.USQLCommandArgs()
	if err != nil {
		return nil, err
	}
	// SQL Server and Dameng can negotiate encryption during login even on older
	// assets that do not set UseSSL. An older client cannot report that outcome.
	requireReport := opt.UseSSL || opt.Schema == "dameng" || (opt.Schema == "sqlserver" && !opt.SQLServerDisableEncrypt)
	conn, err := startManagedUSQL(opt, args, requireReport)
	if err != nil {
		return nil, err
	}
	if err := conn.waitDatabaseConnection(opt.ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// KoKo always owns both the command policy and the editor input. The PTY
// still carries terminal output, resizing and the initial password exchange.
func startManagedUSQL(opt *sqlOption, args []string, requireReport bool, env ...string) (_ *USQLConn, err error) {
	conn := &USQLConn{}
	defer func() {
		if err != nil {
			_ = conn.Close()
		}
	}()
	parent, control, err := commandcontrol.SocketPair()
	if err != nil {
		return nil, err
	}
	input, writer, err := os.Pipe()
	if err != nil {
		_ = parent.Close()
		_ = control.Close()
		return nil, err
	}
	conn.input = writer
	var files usqlFiles
	args = append(args, "--command-control-fd="+strconv.Itoa(files.add(control)))
	args = append(args, "--command-input-fd="+strconv.Itoa(files.add(input)))
	// Older binaries reject this flag before opening a TLS-enabled asset.
	if requireReport {
		args = append(args, "--report-database-connection")
	}
	conn.LocalCommand, err = opt.launchUSQL(args, files, env...)
	// Drop the inherited ends before the handshake so an early child exit is visible.
	_ = control.Close()
	_ = input.Close()
	if err != nil {
		_ = parent.Close()
		return nil, err
	}
	ctx := opt.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	conn.control, err = commandcontrol.AcceptDatabase(ctx, parent)
	if err != nil {
		if requireReport && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return nil, fmt.Errorf("usql exited before initialization. Check that KoKo and its bundled usql are from the same release: %w", err)
		}
		return nil, fmt.Errorf("usql command control handshake: %w", err)
	}
	if requireReport && !conn.control.ReportsDatabaseConnection() {
		return nil, errors.New("usql cannot report the database connection result. Check that KoKo and its bundled usql are from the same release")
	}
	return conn, nil
}

func (conn *USQLConn) waitDatabaseConnection(ctx context.Context) error {
	if !conn.control.ReportsDatabaseConnection() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := conn.control.WaitDatabaseConnection(openCtx); err != nil {
		return fmt.Errorf("usql database connection: %w", err)
	}
	return nil
}

type USQLConn struct {
	*localcommand.LocalCommand
	control *commandcontrol.Session
	input   *os.File
}

func (conn *USQLConn) NativeCommandSession() *commandcontrol.Session { return conn.control }

func (conn *USQLConn) Write(p []byte) (int, error) {
	if conn.input == nil {
		return 0, errors.New("missing managed editor input")
	}
	if err := conn.input.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return 0, err
	}
	return conn.input.Write(p)
}

func (conn *USQLConn) KeepAlive() error { return nil }

func (conn *USQLConn) Close() error {
	// Input may already be blocked; close the process without another PTY write.
	if conn.input != nil {
		_ = conn.input.Close()
	}
	if conn.control != nil {
		_ = conn.control.Close()
	}
	if conn.LocalCommand != nil {
		return conn.LocalCommand.Close()
	}
	return nil
}

func (o *sqlOption) tlsReferences() (ca, cert, key string) {
	if o.CaCert != "" {
		ca = usqltls.CAFile
	}
	if o.ClientCert != "" {
		cert = usqltls.CertFile
	}
	if o.CertKey != "" {
		key = usqltls.KeyFile
	}
	return
}

func (o *sqlOption) tlsMaterial() usqltls.Material {
	if !o.UseSSL {
		return usqltls.Material{}
	}
	switch o.Schema {
	case "oracle", "sqlserver", "dameng":
		// These WebCLI drivers do not consume asset certificate material.
		return usqltls.Material{}
	}
	m := usqltls.Material{CA: o.CaCert, Cert: o.ClientCert, Key: o.CertKey}
	if m.Key != "" {
		for name, value := range o.GetConnectionOptions() {
			if usqltls.IsMongoKeyPassword(name) {
				m.KeyPassword = value
			}
		}
	}
	return m
}

func newUSQLWorkDir(cred *syscall.Credential) (string, func(), error) {
	// Create and remove the directory as the client, including when KoKo is root.
	// The system utilities live in different locations on Debian, Alpine and macOS.
	command := func(args ...string) *exec.Cmd {
		cmd := exec.Command("/usr/bin/env", args...)
		cmd.Dir = "/"
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
		return cmd
	}
	const prefix = "/tmp/koko-usql-session-"
	out, err := command("mktemp", "-d", prefix+"XXXXXX").Output()
	if err != nil {
		return "", nil, fmt.Errorf("create usql working directory: %w", err)
	}
	dir := strings.TrimSuffix(string(out), "\n")
	if ok, _ := filepath.Match(prefix+"??????", dir); !ok {
		return "", nil, errors.New("unexpected usql working directory from mktemp")
	}
	cleanup := func() {
		if err := command("rm", "-rf", dir).Run(); err != nil {
			logger.Warnf("Remove usql session directory %s: %s", dir, err)
		}
	}
	return dir, cleanup, nil
}

type usqlFiles []*os.File

// add returns the descriptor the child receives through exec.Cmd.ExtraFiles.
func (files *usqlFiles) add(file *os.File) int {
	fd := 3 + len(*files)
	*files = append(*files, file)
	return fd
}

type usqlProcess struct {
	credential *syscall.Credential
	env        []string
	extraFiles usqlFiles
	tlsReader  *os.File
}

func (p *usqlProcess) closeTLS() {
	if p.tlsReader != nil {
		_ = p.tlsReader.Close()
	}
}

// The caller's files keep their descriptor numbers; the optional TLS pipe follows.
// The caller retains ownership of files and may close them after launchUSQL returns.
func (o *sqlOption) launchUSQL(args []string, files usqlFiles, env ...string) (*localcommand.LocalCommand, error) {
	p, err := o.prepareUSQL(files, env...)
	if err != nil {
		return nil, err
	}
	defer p.closeTLS()
	dir, cleanup, err := newUSQLWorkDir(p.credential)
	if err != nil {
		return nil, err
	}
	cmd, err := localcommand.New("usql", args,
		localcommand.WithCmdCredential(p.credential),
		localcommand.WithEnv(append(p.env, "TMPDIR="+dir)),
		localcommand.WithWorkDir(dir),
		localcommand.WithPtyWin(o.win.Width, o.win.Height),
		localcommand.WithExtraFiles(p.extraFiles...),
		localcommand.WithExitCleanup(cleanup),
	)
	if err != nil {
		cleanup()
	}
	return cmd, err
}

func (o *sqlOption) usqlOutput(cmd *exec.Cmd) ([]byte, error) {
	p, err := o.prepareUSQL(cmd.ExtraFiles)
	if err != nil {
		return nil, err
	}
	defer p.closeTLS()
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: p.credential}
	cmd.Dir = "/" // Non-interactive driver discovery needs no writable directory.
	cmd.Env = p.env
	cmd.ExtraFiles = p.extraFiles
	return cmd.CombinedOutput()
}

func (o *sqlOption) prepareUSQL(files usqlFiles, env ...string) (*usqlProcess, error) {
	cred, err := usqlCredential()
	if err != nil {
		return nil, err
	}
	p := &usqlProcess{
		credential: cred,
		env:        append(env, "USQL_HISTORY=/dev/null", "USQL_PAGER="),
		extraFiles: slices.Clip(files),
	}
	material := o.tlsMaterial()
	if material == (usqltls.Material{}) {
		return p, nil
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p.tlsReader = r
	fd := p.extraFiles.add(r)
	p.env = append(p.env, usqltls.Env+"="+strconv.Itoa(fd))
	go material.WriteToPipe(w)
	return p, nil
}

func (o *sqlOption) USQLCommandArgs() ([]string, error) {
	if o.Schema == "db2" && strings.TrimSpace(o.DBName) == "" {
		return nil, errors.New("Db2 requires a database name; configure the asset's default database")
	}
	var dsnURL url.URL
	dsnURL.Scheme = o.Schema
	dsnURL.Host = net.JoinHostPort(o.Host, strconv.Itoa(o.Port))
	dsnURL.User = url.UserPassword(o.Username, o.Password)
	dsnURL.Path = o.DBName
	params := url.Values{}
	if o.Schema == "postgres" {
		params.Set("sslmode", "disable")
		params.Set("connect_timeout", "10")
	}
	if o.Schema == "mysql" || o.Schema == "maria" || o.Schema == "mariadb" {
		params.Set("tls", "false")
	}
	if o.UseSSL {
		if (o.Schema == "clickhouse" || o.Schema == "postgres" || o.Schema == "mysql" || o.Schema == "maria" || o.Schema == "mariadb") &&
			(o.ClientCert == "") != (o.CertKey == "") {
			return nil, errors.New("database client certificate and key must be configured together")
		}
		caCertPath, clientCertPath, clientCertKeyPath := o.tlsReferences()

		switch o.Schema {
		case "clickhouse":
			params.Set("secure", "true")
			if o.ServerName != "" {
				params.Set("tls_server_name", o.ServerName)
			}
			if o.AllowInvalidCert {
				params.Set("skip_verify", "true")
			}
			if caCertPath != "" {
				params.Set("ssl-ca", caCertPath)
			}
			if clientCertPath != "" {
				params.Set("ssl-cert", clientCertPath)
				params.Set("ssl-key", clientCertKeyPath)
			}
		case "db2":
			params.Set("ssl", "true")
			if o.ServerName != "" {
				params.Set("ssl-server-name", o.ServerName)
			}
			if caCertPath != "" {
				params.Set("ssl-ca", caCertPath)
			}
			if clientCertPath != "" {
				params.Set("ssl-cert", clientCertPath)
			}
			if clientCertKeyPath != "" {
				params.Set("ssl-key", clientCertKeyPath)
			}
		case "postgres":
			mode := o.SqlPgSSLMode
			if mode == "" {
				mode = "verify-full"
			}
			switch mode {
			case "prefer", "require", "verify-ca", "verify-full":
			default:
				return nil, errors.New("unsupported PostgreSQL SSL mode")
			}
			params.Set("sslmode", mode)
			if o.ServerName != "" && o.ServerName != o.Host {
				params.Set("hostaddr", o.Host)
				dsnURL.Host = net.JoinHostPort(o.ServerName, strconv.Itoa(o.Port))
			}

			if caCertPath != "" {
				params.Set("sslrootcert", caCertPath)
			}

			if clientCertPath != "" {
				params.Set("sslcert", clientCertPath)
			}

			if clientCertKeyPath != "" {
				params.Set("sslkey", clientCertKeyPath)
			}

		case "mysql", "maria", "mariadb", "oceanbase", "oboracle":
			params.Set("tls", "custom")
			params.Set("ssl-ca", caCertPath)
			params.Set("ssl-cert", clientCertPath)
			params.Set("ssl-key", clientCertKeyPath)
			params.Set("ssl-server-name", o.ServerName)
			params.Set("ssl-insecure", strconv.FormatBool(o.AllowInvalidCert))
		}
	}

	if len(o.DataMaskingRules) > 0 {
		rules := model.DataMaskingRules(o.DataMaskingRules)
		sort.Sort(rules)
		var activeRules []model.DataMaskingRule
		for _, rule := range rules {
			if rule.IsActive {
				activeRules = append(activeRules, rule)
			}
		}
		rulesJson, err := json.Marshal(activeRules)
		if err != nil {
			return nil, err
		}
		params.Set("data-masking-rules", string(rulesJson))
	}

	switch o.Schema {
	case "sqlserver":
		if o.SQLServerDisableEncrypt {
			params.Set("encrypt", "disable")
		}
	case "oracle":
		if o.OracleUseSYSDBA {
			params.Set("DBA PRIVILEGE", "SYSDBA")
		}
	default:
	}
	dsnURL.RawQuery = params.Encode()
	dsn := dsnURL.String()
	prompt1 := "--variable=PROMPT1=" + o.Schema + "%R%#"

	// KoKo collects the account password before launching usql. Let a failed
	// supplied password end this connection instead of usql recursively opening
	// an unlimited independent password prompt.
	return []string{dsn, prompt1, "--no-password", "--no-init"}, nil
}
