package commandcontrol

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"

	"github.com/jumpserver/koko/internal/dbconn"
)

// DatabaseTLSResult returns a fixed diagnostic when the cause is a TLS error.
func DatabaseTLSResult(err error) DatabaseConnectionResult {
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var verification *tls.CertificateVerificationError
	var invalid x509.CertificateInvalidError
	switch {
	case errors.As(err, &authority), errors.Is(err, dbconn.ErrUnknownAuthority):
		return DatabaseUnknownAuthority
	case errors.As(err, &hostname):
		return DatabaseHostnameMismatch
	case errors.As(err, &verification), errors.As(err, &invalid):
		return DatabaseInvalidCertificate
	case errors.Is(err, dbconn.ErrInvalidCACertificate):
		return DatabaseInvalidCA
	case errors.Is(err, dbconn.ErrInvalidClientCertificate):
		return DatabaseInvalidClientCertificate
	case errors.Is(err, dbconn.ErrInvalidTLSConfig):
		return DatabaseInvalidTLSConfig
	case errors.Is(err, dbconn.ErrTLSNotSupported), errors.Is(err, http.ErrSchemeMismatch):
		return DatabaseTLSNotSupported
	case errors.Is(err, dbconn.ErrTLSHandshake), dbconn.IsTLSHandshakeError(err):
		return DatabaseTLSHandshakeFailed
	}
	return ""
}
