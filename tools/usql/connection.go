package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"syscall"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/jumpserver/koko/internal/dbconn"
	"github.com/jumpserver/koko/pkg/commandcontrol"
)

func databaseConnectionResult(err error) commandcontrol.DatabaseConnectionResult {
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var verification *tls.CertificateVerificationError
	var invalid x509.CertificateInvalidError
	var network net.Error
	var server *clickhouse.Exception
	switch {
	case err == nil:
		return commandcontrol.DatabaseConnected
	case errors.As(err, &authority):
		return commandcontrol.DatabaseUnknownAuthority
	case errors.As(err, &hostname):
		return commandcontrol.DatabaseHostnameMismatch
	case errors.As(err, &verification), errors.As(err, &invalid):
		return commandcontrol.DatabaseInvalidCertificate
	case errors.Is(err, dbconn.ErrInvalidCACertificate):
		return commandcontrol.DatabaseInvalidCA
	case dbconn.IsTLSHandshakeError(err):
		return commandcontrol.DatabaseTLSHandshakeFailed
	case errors.Is(err, syscall.ECONNREFUSED):
		return commandcontrol.DatabaseConnectionRefused
	case errors.As(err, &network) && network.Timeout():
		return commandcontrol.DatabaseConnectionTimedOut
	case errors.As(err, &server) && server.Code == 516:
		return commandcontrol.DatabaseAuthenticationFailed
	default:
		return commandcontrol.DatabaseConnectionFailed
	}
}
