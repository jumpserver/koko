package dbconn

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"strings"

	dm "gitee.com/chunanyong/dm"
	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	ob "github.com/oceanbase/go-oceanbase-driver"
	oranetwork "github.com/sijms/go-ora/v2/network"
)

var (
	ErrInvalidCACertificate     = errors.New("invalid database CA certificate")
	ErrInvalidClientCertificate = errors.New("invalid database client certificate")
	ErrInvalidTLSConfig         = errors.New("invalid database TLS configuration")
	ErrTLSNotSupported          = errors.New("database server does not support TLS")
	ErrUnknownAuthority         = errors.New("database TLS certificate authority is not trusted")
	ErrTLSHandshake             = errors.New("database TLS handshake failed")
)

func IsTLSHandshakeError(err error) bool {
	var record tls.RecordHeaderError
	var alert tls.AlertError
	if errors.As(err, &record) || errors.As(err, &alert) {
		return true
	}
	// crypto/tls on TCP wraps its unexported peer alert in a "remote error" OpError.
	return findTLSCause(err, func(e error) error {
		if op, ok := e.(*net.OpError); ok && op.Op == "remote error" && op.Err != nil && strings.HasPrefix(op.Err.Error(), "tls: ") {
			return op
		}
		return nil
	}) != nil
}

// DriverTLSCause preserves typed TLS causes and identifies diagnostics from drivers
// that discard them. An ordinary authentication or network failure has no TLS cause.
func DriverTLSCause(driverName string, err error) error {
	if err == nil {
		return nil
	}
	var verification *tls.CertificateVerificationError
	var hostname x509.HostnameError
	var authority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	if IsTLSHandshakeError(err) || errors.As(err, &verification) || errors.As(err, &hostname) ||
		errors.As(err, &authority) || errors.As(err, &invalid) ||
		errors.Is(err, ErrInvalidCACertificate) || errors.Is(err, ErrInvalidClientCertificate) || errors.Is(err, ErrInvalidTLSConfig) ||
		errors.Is(err, ErrUnknownAuthority) || errors.Is(err, ErrTLSHandshake) || errors.Is(err, ErrTLSNotSupported) {
		return err
	}
	if errors.Is(err, mysql.ErrNoTLS) || errors.Is(err, ob.ErrNoTLS) || errors.Is(err, pq.ErrSSLNotSupported) || errors.Is(err, http.ErrSchemeMismatch) {
		return ErrTLSNotSupported
	}
	switch driverName {
	case "pg", "pgsql", "postgres", "postgresql", "pgx":
		return findTLSCause(err, func(e error) error {
			if e.Error() == "server refused TLS connection" { // pgx SSLRequest rejection
				return ErrTLSNotSupported
			}
			return nil
		})
	case "mssql", "sqlserver":
		return findTLSCause(err, sqlServerTLSCause)
	case "oracle":
		var ora *oranetwork.OracleError
		if errors.As(err, &ora) && (ora.ErrCode == 29024 || ora.ErrCode == 28860) {
			return ErrTLSHandshake
		}
	case "dm", "dameng":
		var vendor *dm.DmError
		if errors.As(err, &vendor) && vendor.ErrCode == 20002 {
			// The vendor puts both TLS alerts and untyped socket errors in this code.
			_, cause, _ := strings.Cut(vendor.Error(), "\n")
			switch {
			case cause == "":
				return ErrTLSHandshake
			case cause == "sslCertPath and sslKeyPath can not be empty!", strings.HasPrefix(cause, "open "):
				return ErrInvalidTLSConfig
			default:
				return tlsTextCause(cause)
			}
		}
	}
	return nil
}

func findTLSCause(err error, match func(error) error) error {
	for ; err != nil; err = errors.Unwrap(err) {
		if cause := match(err); cause != nil {
			return cause
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				if cause := findTLSCause(child, match); cause != nil {
					return cause
				}
			}
			return nil
		}
	}
	return nil
}

func sqlServerTLSCause(err error) error {
	message := err.Error()
	switch message {
	case "server does not support encryption":
		return ErrTLSNotSupported
	case "encrypt negotiation failed":
		return ErrTLSHandshake
	}
	// TDS 7.4 formats Handshake with %v. EOF and socket timeouts can have the same outer text.
	if cause, ok := strings.CutPrefix(message, "TLS Handshake failed: "); ok {
		return tlsTextCause(cause)
	}
	if strings.HasPrefix(message, "failed to setup TLS: ") {
		return ErrInvalidTLSConfig
	}
	return nil
}

func tlsTextCause(cause string) error {
	certificate := strings.TrimPrefix(cause, "tls: failed to verify certificate: ")
	const unknownAuthority = "x509: certificate signed by unknown authority"
	if certificate == unknownAuthority || strings.HasPrefix(certificate, unknownAuthority+" (") {
		return ErrUnknownAuthority
	}
	if strings.HasPrefix(cause, "tls: ") || strings.HasPrefix(cause, "x509: ") ||
		strings.HasPrefix(cause, "remote error: tls: ") || strings.HasPrefix(cause, "local error: tls: ") {
		return ErrTLSHandshake
	}
	return nil
}
