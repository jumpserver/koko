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

// CreateFileOperationLogs accepts only the batch endpoint's explicit commit
// acknowledgement. A proxy login page must not drain the local audit queue.
func (s *JMService) CreateFileOperationLogs(logs []model.FTPLog) (int, error) {
	resp, err := s.authClient.Post(FTPLogListURL+"batch/", map[string]any{"logs": logs}, nil)
	if resp == nil {
		return 0, err
	}
	if err == nil && resp.StatusCode != http.StatusNoContent {
		err = fmt.Errorf("unexpected FTP batch response: %d", resp.StatusCode)
	}
	return resp.StatusCode, err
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
