package srvconn

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/jumpserver/koko/internal/usqltls"
	"github.com/jumpserver/koko/pkg/commandcontrol"
	"github.com/jumpserver/koko/pkg/localcommand"
)

var errInvalidMongoProxyURL = errors.New("invalid MongoDB HTTP proxy URL")

var (
	_ ServerConnection = (*MongoDBConn)(nil)
)

func NewMongoDBConnection(ops ...SqlOption) (*MongoDBConn, error) {
	args := &sqlOption{
		Username:         os.Getenv("USER"),
		Password:         os.Getenv("PASSWORD"),
		Host:             "127.0.0.1",
		Port:             27017,
		DBName:           "test",
		UseSSL:           false,
		CaCert:           "",
		CertKey:          "",
		AllowInvalidCert: false,
		win: Windows{
			Width:  80,
			Height: 120,
		},
	}
	for _, setter := range ops {
		setter(args)
	}

	usesTLS, err := checkMongoDBAccount(args)
	if err != nil {
		if result := commandcontrol.DatabaseTLSResult(usqltls.MongoServerErrors(err)); result != "" {
			return nil, result
		}
		return nil, err
	}
	conn, err := startManagedNoSQL(args, "MongoDB", args.MongoDBCommandArgs(), usesTLS, args.MongoDBCommandEnv()...)
	if err != nil {
		return nil, err
	}
	return &MongoDBConn{conn}, nil
}

type MongoDBConn struct{ *USQLConn }

func startManagedNoSQL(opt *sqlOption, name string, args []string, requireReport bool, env ...string) (*USQLConn, error) {
	conn, err := startManagedUSQL(opt, args, requireReport, env...)
	if err != nil {
		return nil, err
	}
	var passwordErr error
	if opt.Password != "" {
		if _, err = MatchLoginPrefix("Enter password:", name, conn.LocalCommand); err != nil {
			_ = conn.Close()
			return nil, err
		}
		_, passwordErr = doNoSQLLogin(opt, conn.LocalCommand)
	}
	err = conn.waitDatabaseConnection(opt.ctx)
	if passwordErr != nil {
		// A failed child can send its diagnostic, then close the PTY before
		// the password submission's newline is read.
		var result commandcontrol.DatabaseConnectionResult
		if !errors.As(err, &result) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			err = passwordErr
		}
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// Readline redraws its password prompt for every injected character. Consume
// through the password submission's newline, without reading any shell prompt.
func doNoSQLLogin(opt *sqlOption, lcmd *localcommand.LocalCommand) (*localcommand.LocalCommand, error) {
	timer := time.AfterFunc(time.Minute, func() { _ = lcmd.Close() })
	defer timer.Stop()
	password := []byte(opt.Password + "\r")
	n, err := lcmd.Write(password)
	if err == nil && n != len(password) {
		err = io.ErrShortWrite
	}
	if err != nil {
		_ = lcmd.Close()
		return lcmd, err
	}
	var b [1]byte
	for range 1024 * 1024 {
		n, err = lcmd.Read(b[:])
		if n > 0 && b[0] == '\n' {
			return lcmd, nil
		}
		if err != nil {
			_ = lcmd.Close()
			return lcmd, fmt.Errorf("finish NoSQL password input: %w", err)
		}
	}
	_ = lcmd.Close()
	return lcmd, errors.New("NoSQL password prompt exceeds 1 MiB")
}

func addMongoParamsWithSSL(args *sqlOption, params map[string]string) {
	if args.UseSSL {
		params["tls"] = "true"
		ca, _, key := args.tlsReferences()
		if ca != "" {
			params["tlsCAFile"] = ca
		}
		if key != "" {
			params["tlsCertificateKeyFile"] = key
		}
		if args.AllowInvalidCert {
			params["tlsInsecure"] = "true"
		}
	}
}

func (opt *sqlOption) GetAuthSource() string {
	//  authSource 默认是 admin，通过 platform 的 protocol 设置，修改这个认证的值
	// https://www.mongodb.com/docs/manual/reference/connection-string/#mongodb-urioption-urioption.authSource
	if opt.AuthSource == "" {
		return "admin"
	}
	return opt.AuthSource
}

func (opt *sqlOption) GetConnectionOptions() map[string]string {
	if opt.ConnectionOptions == "" {
		return nil
	}
	opts := strings.Split(opt.ConnectionOptions, "&")
	if len(opts) == 0 {
		return nil
	}
	optMap := make(map[string]string, len(opts))
	for _, item := range opts {
		kv := strings.Split(item, "=")
		if len(kv) != 2 {
			continue
		}
		optMap[kv[0]] = kv[1]

	}
	return optMap
}

func (opt *sqlOption) GetParams() (params map[string]string) {
	params = map[string]string{
		"authSource": opt.GetAuthSource(),
	}
	connectionOpts := opt.GetConnectionOptions()
	if len(connectionOpts) > 0 {
		for k, v := range connectionOpts {
			if opt.UseSSL && opt.CertKey != "" && usqltls.IsMongoKeyPassword(k) {
				continue
			}
			params[k] = v
		}
	}
	addMongoParamsWithSSL(opt, params)
	return
}

func (opt *sqlOption) MongoDBCommandArgs() []string {
	host := net.JoinHostPort(opt.Host, strconv.Itoa(opt.Port))
	params := opt.GetParams()
	if opt.ProxyURL != "" {
		params["proxy"] = opt.ProxyURL
	}
	u := buildMongoDBURL(
		MongoHost(host),
		MongoDBName(opt.DBName),
		MongoParams(params),
	)
	return noSQLCommandArgs(u, opt)
}

// Passwords are sent through the existing PTY login exchange, never in argv.
// An explicitly empty password suppresses an independent usql password prompt.
func noSQLCommandArgs(u *url.URL, opt *sqlOption) []string {
	flag := "--no-password"
	if opt.Username != "" || opt.Password != "" {
		u.User = url.UserPassword(opt.Username, "")
	}
	if opt.Password != "" {
		u.User = url.User(opt.Username)
		flag = "--password"
	}
	return []string{u.String(), "--no-init", "--quiet", flag}
}

func (opt *sqlOption) MongoDBCommandEnv() []string {
	if opt.ProxyURL == "" {
		return nil
	}
	return []string{
		"ALL_PROXY=" + opt.ProxyURL,
		"HTTP_PROXY=" + opt.ProxyURL,
		"HTTPS_PROXY=" + opt.ProxyURL,
	}
}

func checkMongoDBAccount(args *sqlOption) (usesTLS bool, err error) {
	host := net.JoinHostPort(args.Host, strconv.Itoa(args.Port))
	params := args.GetParams()
	u := buildMongoDBURL(
		MongoHost(host),
		MongoAuth(args.Username, args.Password),
		MongoDBName(args.DBName),
		MongoParams(params),
	)
	clientOptions, err := args.tlsMaterial().MongoOptions(u)
	if err != nil {
		return false, err
	}
	if args.ProxyURL != "" {
		dialer, err := newMongoProxyDialer(args.ProxyURL)
		if err != nil {
			return false, err
		}
		clientOptions.SetDialer(dialer)
	}
	client, err := mongo.Connect(clientOptions)
	if err != nil {
		return false, err
	}
	defer func() {
		_ = client.Disconnect(context.TODO())
	}()
	return clientOptions.TLSConfig != nil, client.Ping(context.TODO(), nil)
}

type mongoProxyDialer struct {
	proxyAddr string
	dialer    net.Dialer
}

func newMongoProxyDialer(proxyURL string) (*mongoProxyDialer, error) {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, errInvalidMongoProxyURL
	}
	if u.Scheme != "http" || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" ||
		(u.Path != "" && u.Path != "/") {
		return nil, errInvalidMongoProxyURL
	}
	return &mongoProxyDialer{proxyAddr: u.Host}, nil
}

func (d *mongoProxyDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := d.dialer.DialContext(ctx, network, d.proxyAddr)
	if err != nil {
		return nil, err
	}
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: address},
		Host:   address,
		Header: make(http.Header),
	}
	if err = req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("mongodb proxy connect %s via %s failed: %s", address, d.proxyAddr, resp.Status)
	}
	return conn, nil
}

type MongoOpt func(*url.URL)

func BuildMongoDBURI(opts ...MongoOpt) string {
	return buildMongoDBURL(opts...).String()
}

func buildMongoDBURL(opts ...MongoOpt) *url.URL {
	mongoURI := &url.URL{Scheme: "mongodb"}
	for _, setter := range opts {
		setter(mongoURI)
	}
	if mongoURI.Path == "" && mongoURI.RawQuery != "" {
		mongoURI.Path = "/" // The MongoDB driver requires a slash before URI options.
	}
	return mongoURI
}

func MongoHost(host string) MongoOpt {
	return func(u *url.URL) {
		u.Host = host
	}
}

func MongoAuth(user, password string) MongoOpt {
	return func(u *url.URL) {
		if user == "" || password == "" {
			return
		}
		u.User = url.UserPassword(user, password)
	}
}

func MongoDBName(dbName string) MongoOpt {
	return func(u *url.URL) {
		u.Path = dbName
	}
}

func MongoParams(params ...map[string]string) MongoOpt {
	return func(u *url.URL) {
		values := url.Values{}
		for i := range params {
			for k, v := range params[i] {
				values.Set(k, v)
			}
		}
		u.RawQuery = values.Encode()
	}
}
