package commandcontrol

import (
	"context"
	"errors"
)

// DatabaseConnectionResult contains only fixed diagnostics safe to show and audit.
type DatabaseConnectionResult string

const (
	DatabaseConnected            DatabaseConnectionResult = "connected"
	DatabaseUnknownAuthority     DatabaseConnectionResult = "Database TLS certificate authority is not trusted"
	DatabaseHostnameMismatch     DatabaseConnectionResult = "Database TLS certificate does not match the asset hostname"
	DatabaseInvalidCertificate   DatabaseConnectionResult = "Database TLS certificate verification failed"
	DatabaseInvalidCA            DatabaseConnectionResult = "Database CA certificate is not valid PEM"
	DatabaseTLSHandshakeFailed   DatabaseConnectionResult = "Database TLS handshake failed"
	DatabaseConnectionRefused    DatabaseConnectionResult = "Database connection refused"
	DatabaseConnectionTimedOut   DatabaseConnectionResult = "Database connection timed out"
	DatabaseAuthenticationFailed DatabaseConnectionResult = "Database authentication failed"
	DatabaseConnectionFailed     DatabaseConnectionResult = "Database connection failed"
)

// ReportDatabaseConnection is sent once, before the editor starts using the socket.
func (c *Client) ReportDatabaseConnection(result DatabaseConnectionResult) error {
	return writeMessage(c.conn, message{Type: "database_connection", Message: string(result)})
}

// WaitDatabaseConnection consumes the startup frame before Serve takes ownership.
func (s *Session) WaitDatabaseConnection(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	m, err := readMessage(s.conn)
	if !stop() || ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if m.Type != "database_connection" || m.ID != 0 {
		return errProtocol
	}
	switch result := DatabaseConnectionResult(m.Message); result {
	case DatabaseConnected:
		return nil
	case DatabaseUnknownAuthority, DatabaseHostnameMismatch, DatabaseInvalidCertificate, DatabaseInvalidCA,
		DatabaseTLSHandshakeFailed, DatabaseConnectionRefused, DatabaseConnectionTimedOut,
		DatabaseAuthenticationFailed, DatabaseConnectionFailed:
		return errors.New(string(result))
	default:
		return errProtocol
	}
}
