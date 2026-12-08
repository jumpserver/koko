// Package clickhouse extends the upstream usql driver with asset TLS certificates.
package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/churl"
	"github.com/xo/dburl"
	"github.com/xo/usql/drivers"
	_ "github.com/xo/usql/drivers/clickhouse"

	"github.com/jumpserver/koko/internal/dbconn"
	"github.com/jumpserver/koko/internal/usqltls"
)

func init() {
	registry := drivers.Available()
	d := registry["clickhouse"]
	d.Open = func(_ context.Context, source *dburl.URL, _, _ func() io.Writer) (func(string, string) (*sql.DB, error), error) {
		return func(driver, dsn string) (*sql.DB, error) {
			// dburl drops IPv6 brackets when rebuilding the ClickHouse DSN.
			if source.OriginalScheme == "clickhouse" && strings.HasPrefix(source.Host, "[") && source.Port() != "" {
				dsn = source.String()
			}
			u, err := churl.Parse(dsn)
			if err != nil {
				return nil, errors.New("invalid ClickHouse connection URL")
			}
			q := u.Query()
			if !q.Has("ssl-ca") && !q.Has("ssl-cert") && !q.Has("ssl-key") {
				return sql.Open(driver, dsn)
			}
			opts, err := certificateOptions(u, q)
			if err != nil {
				return nil, err
			}
			return ch.OpenDB(opts), nil
		}, nil
	}
	registry["clickhouse"] = d
}

func certificateOptions(u *url.URL, q url.Values) (*ch.Options, error) {
	var config dbconn.Config
	for _, file := range []struct {
		param string
		pem   *string
	}{
		{"ssl-ca", &config.TLS.CACert},
		{"ssl-cert", &config.TLS.ClientCert},
		{"ssl-key", &config.TLS.ClientKey},
	} {
		if path := q.Get(file.param); path != "" {
			content, err := usqltls.ReadFile(path)
			if err != nil || len(content) == 0 {
				return nil, fmt.Errorf("cannot load ClickHouse %s file", file.param)
			}
			*file.pem = string(content)
		}
		// Unrecognized DSN parameters become settings sent to ClickHouse.
		q.Del(file.param)
	}
	u.RawQuery = q.Encode()
	opts, err := ch.ParseDSN(u.String())
	if err != nil {
		return nil, err
	}
	if opts.TLS == nil {
		return nil, errors.New("ClickHouse certificate files require secure=true")
	}
	config.TLS.Enabled = true
	config.TLS.ServerName = opts.TLS.ServerName
	config.TLS.InsecureSkipVerify = opts.TLS.InsecureSkipVerify
	opts.TLS, err = dbconn.MakeTLS(config, false)
	return opts, err
}
