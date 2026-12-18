// Package mongoservice provides Chen's native MongoDB connections.
package mongoservice

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jumpserver/koko/internal/dbconn"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const connectTimeout = 10 * time.Second

// ConfigError is a static diagnostic safe to return for invalid workbench settings.
type ConfigError string

func (e ConfigError) Error() string { return string(e) }

// ValidateConfig checks the same options used by Open without dialing a server.
func ValidateConfig(c dbconn.Config) error {
	_, err := clientOptions(c)
	return err
}

// Open authenticates and checks the single endpoint owned by the grant.
func Open(ctx context.Context, c dbconn.Config) (*mongo.Client, error) {
	opts, err := clientOptions(c)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, err
	}
	if err = client.Ping(ctx, nil); err != nil {
		_ = Close(client)
		return nil, err
	}
	return client, nil
}

// Close releases pooled connections after the session's request contexts have ended.
func Close(client *mongo.Client) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return client.Disconnect(ctx)
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

func (f dialFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return f(ctx, network, address)
}

func clientOptions(c dbconn.Config) (*options.ClientOptions, error) {
	host := c.Host
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
		if ip, err := netip.ParseAddr(host); err != nil || !ip.Is6() {
			return nil, ConfigError("invalid MongoDB IPv6 endpoint")
		}
	}
	if host == "" || strings.ContainsAny(host, ",/\\@[]?#") || strings.ContainsFunc(host, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return nil, ConfigError("invalid MongoDB endpoint host")
	}
	if strings.ContainsAny(host, ":%") {
		if _, err := netip.ParseAddr(host); err != nil {
			return nil, ConfigError("invalid MongoDB endpoint host")
		}
	}
	if c.Port < 1 || c.Port > 65535 {
		return nil, ConfigError("invalid MongoDB endpoint port")
	}
	opts := options.Client().SetHosts([]string{net.JoinHostPort(host, strconv.Itoa(c.Port))}).
		SetAppName("Chen").SetDirect(true).SetMaxPoolSize(4).SetMaxConnIdleTime(time.Minute).
		SetConnectTimeout(connectTimeout).SetServerSelectionTimeout(connectTimeout).
		SetRetryReads(false).SetRetryWrites(false)
	tlsConfig, err := dbconn.MakeTLS(c, false)
	if err != nil {
		return nil, ConfigError("invalid MongoDB asset TLS configuration")
	}
	if tlsConfig != nil {
		opts.SetTLSConfig(tlsConfig)
	}
	if c.DialContext != nil {
		opts.SetDialer(dialFunc(c.DialContext))
	}
	credential := options.Credential{
		Username: c.User, Password: c.Password, PasswordSet: true, AuthSource: c.MongoAuthSource,
	}
	if err := applyConnectionOptions(opts, &credential, c.MongoConnectionOptions, c.TLS.Enabled); err != nil {
		return nil, err
	}
	if credential.AuthSource == "" {
		credential.AuthSource = "admin"
	}
	if strings.ContainsFunc(credential.AuthSource, unicode.IsControl) {
		return nil, ConfigError("invalid MongoDB authSource")
	}
	if c.User == "" {
		return nil, ConfigError("MongoDB password authentication requires a username")
	}
	opts.SetAuth(credential)
	if err := opts.Validate(); err != nil {
		return nil, ConfigError("invalid MongoDB client options")
	}
	return opts, nil
}

// Connection options come from the platform profile. Only options compatible with
// a bounded, single-endpoint password connection can influence the native client.
func applyConnectionOptions(opts *options.ClientOptions, credential *options.Credential, raw string, tlsEnabled bool) error {
	if len(raw) > 4096 {
		return ConfigError("MongoDB connection options are too long")
	}
	params, err := url.ParseQuery(raw)
	if err != nil {
		return ConfigError("invalid MongoDB connection options")
	}
	seen := make(map[string]bool, len(params))
	for name, values := range params {
		key := strings.ToLower(name)
		if len(values) != 1 || values[0] == "" || seen[key] {
			return ConfigError("empty or repeated MongoDB connection option")
		}
		seen[key] = true
		value := values[0]
		switch key {
		case "authsource":
			// An explicit option overrides the platform's default authentication database.
			credential.AuthSource = value
		case "authmechanism":
			switch strings.ToUpper(value) {
			case "SCRAM-SHA-1", "SCRAM-SHA-256":
				credential.AuthMechanism = strings.ToUpper(value)
			default:
				return ConfigError("MongoDB workbench requires password authentication using SCRAM")
			}
		case "replicaset":
			opts.SetReplicaSet(value)
		case "readpreference":
			mode, err := readpref.ModeFromString(value)
			if err != nil {
				return ConfigError("invalid MongoDB readPreference")
			}
			pref, err := readpref.New(mode)
			if err != nil {
				return ConfigError("invalid MongoDB readPreference")
			}
			opts.SetReadPreference(pref)
		case "directconnection", "loadbalanced", "retryreads", "retrywrites", "tls", "ssl":
			var enabled bool
			switch strings.ToLower(value) {
			case "true":
				enabled = true
			case "false":
			default:
				return ConfigError("invalid MongoDB boolean connection option")
			}
			switch key {
			case "directconnection", "loadbalanced":
				if enabled != (key == "directconnection") {
					return ConfigError("MongoDB workbench requires a direct single-endpoint connection")
				}
			case "retryreads":
				opts.SetRetryReads(enabled)
			case "retrywrites":
				opts.SetRetryWrites(enabled)
			case "tls", "ssl":
				if enabled != tlsEnabled {
					return ConfigError("MongoDB TLS option conflicts with the asset TLS configuration")
				}
			}
		default:
			return ConfigError("unsupported MongoDB workbench connection option")
		}
	}
	return nil
}
