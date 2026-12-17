package postgres

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/jumpserver/koko/internal/dbconn"
	"github.com/jumpserver/koko/internal/usqltls"
)

func caOnlyMode(q url.Values) bool {
	mode := q.Get("sslmode")
	return mode == "verify-ca" || (mode == "require" && q.Get("sslrootcert") != "")
}

func connectionTLS(q url.Values, host string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, InsecureSkipVerify: true}
	if sni := q.Get("sslsni"); sni != "" && !strings.HasPrefix(sni, "1") {
		cfg.ServerName = ""
	}
	read := func(option string) ([]byte, error) {
		value := q.Get(option)
		if q.Get("sslinline") == "true" {
			return []byte(value), nil
		}
		return usqltls.ReadFile(value)
	}
	if q.Get("sslrootcert") != "" {
		data, err := read("sslrootcert")
		if err != nil {
			return nil, fmt.Errorf("%w: cannot read PostgreSQL root CA", dbconn.ErrInvalidTLSConfig)
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(data) {
			return nil, dbconn.ErrInvalidCACertificate
		}
	}
	if (q.Get("sslcert") == "") != (q.Get("sslkey") == "") {
		return nil, dbconn.ErrInvalidClientCertificate
	}
	if q.Get("sslcert") != "" {
		cert, err := read("sslcert")
		if err != nil {
			return nil, dbconn.ErrInvalidClientCertificate
		}
		key, err := read("sslkey")
		if err != nil {
			return nil, dbconn.ErrInvalidClientCertificate
		}
		pair, err := tls.X509KeyPair(cert, key)
		if err != nil {
			return nil, dbconn.ErrInvalidClientCertificate
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	if !caOnlyMode(q) {
		switch q.Get("sslmode") {
		case "verify-full":
			cfg.InsecureSkipVerify = false
			cfg.ServerName = host
		case "require":
			// Without a CA, libpq require requests transport encryption only.
		default:
			return nil, fmt.Errorf("%w: unsupported PostgreSQL TLS mode", dbconn.ErrInvalidTLSConfig)
		}
		return cfg, nil
	}
	cfg.VerifyConnection = func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return errors.New("PostgreSQL server certificate is missing")
		}
		intermediates := x509.NewCertPool()
		for _, cert := range state.PeerCertificates[1:] {
			intermediates.AddCert(cert)
		}
		_, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: cfg.RootCAs, Intermediates: intermediates})
		return err
	}
	return cfg, nil
}

func negotiateTLS(ctx context.Context, conn net.Conn, cfg *tls.Config) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()); close(stopped) })
	defer func() {
		if !stop() {
			<-stopped
		}
		_ = conn.SetDeadline(time.Time{})
	}()
	request := make([]byte, 8)
	binary.BigEndian.PutUint32(request[:4], 8)
	binary.BigEndian.PutUint32(request[4:], 80877103)
	for len(request) > 0 {
		n, err := conn.Write(request)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, io.ErrShortWrite
		}
		request = request[n:]
	}
	var reply [1]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return nil, err
	}
	if reply[0] == 'N' {
		return nil, pq.ErrSSLNotSupported
	}
	if reply[0] != 'S' {
		return nil, errors.New("invalid PostgreSQL SSLRequest response")
	}
	secure := tls.Client(conn, cfg)
	if err := secure.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	return secure, nil
}
