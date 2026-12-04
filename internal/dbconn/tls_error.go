package dbconn

import (
	"crypto/tls"
	"errors"
	"net"
	"strings"
)

var ErrInvalidCACertificate = errors.New("invalid database CA certificate")

func IsTLSHandshakeError(err error) bool {
	var record tls.RecordHeaderError
	var alert tls.AlertError
	if errors.As(err, &record) || errors.As(err, &alert) {
		return true
	}
	// crypto/tls on TCP wraps its unexported peer alert in a "remote error" OpError.
	var op *net.OpError
	for errors.As(err, &op) {
		if op.Op == "remote error" && op.Err != nil && strings.HasPrefix(op.Err.Error(), "tls: ") {
			return true
		}
		err = op.Err
	}
	return false
}
