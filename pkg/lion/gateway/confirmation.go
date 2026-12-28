package gateway

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

type ConfirmationError string

func (e ConfirmationError) Error() string { return string(e) }

func confirmSVNC(ctx context.Context, client *ssh.Client, notify func(int, bool) error) (bool, bool, error) {
	seconds, found := strings.CutPrefix(string(client.ServerVersion()), "SSH-2.0-JumpVNC_confirm_")
	if !found {
		return false, false, nil
	}
	remaining, err := strconv.Atoi(seconds)
	if err != nil || (remaining != 15 && remaining != 30 && remaining != 60) {
		return false, false, ConfirmationError("SVNC-5003")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(remaining+5)*time.Second)
	defer cancel()
	result := make(chan string, 1)
	go func() {
		ok, payload, err := client.SendRequest("svnc-confirm@jumpvnc", true, nil)
		if err != nil || !ok {
			result <- "SVNC-5003"
			return
		}
		result <- string(payload)
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		// Keep the WebSocket active while no Guacamole tunnel exists. A closed
		// browser aborts StartContext, which closes the pending SSH transport.
		if notify != nil {
			if err = notify(max(remaining, 1), false); err != nil {
				return false, false, err
			}
		}
		select {
		case <-ctx.Done():
			return false, false, ConfirmationError("SVNC-5002")
		case <-ticker.C:
			remaining--
		case reply := <-result:
			switch reply {
			case "view", "control":
				if notify != nil {
					err = notify(0, reply == "view")
				}
				return true, reply == "view", err
			case "SVNC-5001", "SVNC-5002", "SVNC-5003", "SVNC-5004":
				return false, false, ConfirmationError(reply)
			default:
				return false, false, ConfirmationError("SVNC-5003")
			}
		}
	}
}

// The ticket is accepted once for SFTP only and dies with the display transport.
func (d *DomainGateway) FileTicket(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, miniTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, d.closeOnce)
	defer stop()
	ok, payload, err := d.sshClient.SendRequest("svnc-file-ticket@jumpvnc", true, nil)
	if err != nil {
		return "", err
	}
	if !ok || len(payload) == 0 {
		return "", errors.New("SVNC file access unavailable")
	}
	return string(payload), nil
}
