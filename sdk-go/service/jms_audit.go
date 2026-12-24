package service

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"

	"github.com/jumpserver/koko/sdk-go/model"
)

// ErrCommandUnconfirmed means replaying a non-idempotent write could duplicate it.
var ErrCommandUnconfirmed = errors.New("command write was not confirmed")

// ErrCommandRejected identifies a batch rejected before Core stores any rows.
var ErrCommandRejected = errors.New("command upload rejected (HTTP 400)")

// CommandWriteRejected distinguishes a failed connection or explicit rejection
// from a lost acknowledgement after a non-idempotent command upload.
func CommandWriteRejected(status int, err error) bool {
	var op *net.OpError
	var cert *tls.CertificateVerificationError
	return (status >= 400 && status < 500 && status != http.StatusRequestTimeout) ||
		status == http.StatusServiceUnavailable ||
		(errors.As(err, &op) && op.Op == "dial") || errors.As(err, &cert)
}

func (s *JMService) CreateFileOperationLog(data model.FTPLog) (err error) {
	_, err = s.authClient.Post(FTPLogListURL, data, nil)
	return
}

func (s *JMService) PushSessionCommand(commands []*model.Command) error {
	var ack string
	resp, err := s.authClient.Post(SessionCommandURL, commands, &ack)
	if resp == nil {
		if CommandWriteRejected(0, err) {
			return errors.New("command upload connection failed")
		}
		return ErrCommandUnconfirmed
	}
	if resp.StatusCode == http.StatusBadRequest && resp.Request != nil && resp.Request.Response == nil {
		return ErrCommandRejected
	}
	if CommandWriteRejected(resp.StatusCode, err) {
		return fmt.Errorf("command upload rejected (HTTP %d)", resp.StatusCode)
	}
	if err != nil || resp.StatusCode != http.StatusCreated || ack != "ok" {
		return ErrCommandUnconfirmed
	}
	return nil
}

func (s *JMService) NotifyCommand(commands []*model.Command) (err error) {
	_, err = s.authClient.Post(NotificationCommandURL, commands, nil)
	return
}
