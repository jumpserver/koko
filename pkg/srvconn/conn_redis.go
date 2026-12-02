package srvconn

import (
	"context"
	"net"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/jumpserver/koko/internal/dbconn"
	"github.com/jumpserver/koko/pkg/localcommand"
)

const (
	redisPrompt = "Enter password:"
)

var (
	_ ServerConnection = (*RedisConn)(nil)
)

func NewRedisConnection(ops ...SqlOption) (*RedisConn, error) {
	var (
		lCmd *localcommand.LocalCommand
		err  error
	)
	args := &sqlOption{
		Username:   os.Getenv("USER"),
		Password:   os.Getenv("PASSWORD"),
		Host:       "127.0.0.1",
		Port:       6379,
		DBName:     "0",
		UseSSL:     false,
		CaCert:     "",
		ClientCert: "",
		CertKey:    "",
		win: Windows{
			Width:  80,
			Height: 120,
		},
	}
	for _, setter := range ops {
		setter(args)
	}

	if err := checkRedisAccount(args); err != nil {
		return nil, err
	}
	lCmd, err = startRedisCommand(args)

	if err != nil {
		return nil, err
	}
	err = lCmd.SetWinSize(args.win.Width, args.win.Height)
	if err != nil {
		_ = lCmd.Close()
		return nil, err
	}
	return &RedisConn{LocalCommand: lCmd}, nil
}

type RedisConn struct {
	*localcommand.LocalCommand
}

func (conn *RedisConn) KeepAlive() error {
	return nil
}

func (conn *RedisConn) Close() error {
	return conn.LocalCommand.Close()
}

func startRedisCommand(opt *sqlOption) (lcmd *localcommand.LocalCommand, err error) {
	cmd := opt.RedisCommandArgs()
	lcmd, err = opt.launchUSQL(cmd, nil)
	if err != nil {
		return nil, err
	}
	if opt.Password != "" {
		lcmd, err = MatchLoginPrefix(redisPrompt, "Redis", lcmd)
		if err != nil {
			return lcmd, err
		}
		lcmd, err = doNoSQLLogin(opt, lcmd)
		if err != nil {
			return lcmd, err
		}
	}
	return lcmd, nil
}

func (opt *sqlOption) RedisCommandArgs() []string {
	u := &url.URL{Scheme: "redis", Host: net.JoinHostPort(opt.Host, strconv.Itoa(opt.Port)), Path: "/" + opt.DBName}
	params := url.Values{}
	if opt.ClusterMode {
		params.Set("cluster", "true")
	}
	if opt.UseSSL {
		u.Scheme = "rediss"
		ca, cert, key := opt.tlsReferences()
		if ca != "" {
			params.Set("tls-ca", ca)
		}
		if cert != "" && key != "" {
			params.Set("tls-cert", cert)
			params.Set("tls-key", key)
		}
		if opt.ServerName != "" {
			params.Set("tls-server-name", opt.ServerName)
		}
		if opt.AllowInvalidCert {
			params.Set("tls-insecure", "true")
		}
	}
	u.RawQuery = params.Encode()
	return noSQLCommandArgs(u, opt)
}

func checkRedisAccount(args *sqlOption) error {
	addr := net.JoinHostPort(args.Host, strconv.Itoa(args.Port))
	tlsConfig, err := dbconn.MakeTLS(dbconn.Config{
		Host: args.Host,
		TLS: dbconn.TLSConfig{
			Enabled: args.UseSSL, ServerName: args.ServerName, InsecureSkipVerify: args.AllowInvalidCert,
			CACert: args.CaCert, ClientCert: args.ClientCert, ClientKey: args.CertKey,
		},
	}, false)
	if err != nil {
		return err
	}

	client := redis.NewClient(&redis.Options{
		Addr:         addr,
		Username:     args.Username,
		Password:     args.Password,
		DialTimeout:  10 * time.Second,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		MaxRetries:   -1,
		TLSConfig:    tlsConfig,
	})
	defer client.Close()
	return client.Ping(context.Background()).Err()
}
