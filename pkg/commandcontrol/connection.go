package commandcontrol

import "context"

// DatabaseConnectionResult contains only fixed diagnostics safe to show and audit.
type DatabaseConnectionResult string

func (r DatabaseConnectionResult) Error() string { return string(r) }

const (
	DatabaseConnected                DatabaseConnectionResult = "connected"
	DatabaseUnknownAuthority         DatabaseConnectionResult = "Database TLS certificate authority is not trusted"
	DatabaseHostnameMismatch         DatabaseConnectionResult = "Database TLS certificate does not match the asset hostname"
	DatabaseInvalidCertificate       DatabaseConnectionResult = "Database TLS certificate verification failed"
	DatabaseInvalidClientCertificate DatabaseConnectionResult = "Database TLS client certificate or key is invalid"
	DatabaseInvalidTLSConfig         DatabaseConnectionResult = "Database TLS configuration is invalid"
	DatabaseInvalidCA                DatabaseConnectionResult = "Database CA certificate is not valid PEM"
	DatabaseTLSNotSupported          DatabaseConnectionResult = "Database server does not support TLS"
	DatabaseTLSHandshakeFailed       DatabaseConnectionResult = "Database TLS handshake failed"
	DatabaseConnectionRefused        DatabaseConnectionResult = "Database connection refused"
	DatabaseConnectionTimedOut       DatabaseConnectionResult = "Database connection timed out"
	DatabaseAuthenticationFailed     DatabaseConnectionResult = "Database authentication failed"
	DatabaseConnectionFailed         DatabaseConnectionResult = "Database connection failed"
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
	case DatabaseUnknownAuthority, DatabaseHostnameMismatch, DatabaseInvalidCertificate, DatabaseInvalidCA, DatabaseInvalidClientCertificate, DatabaseInvalidTLSConfig,
		DatabaseTLSHandshakeFailed, DatabaseTLSNotSupported, DatabaseConnectionRefused, DatabaseConnectionTimedOut,
		DatabaseAuthenticationFailed, DatabaseConnectionFailed:
		return result
	default:
		return errProtocol
	}
}
