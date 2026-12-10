package gateway

import (
	"context"
	"crypto/des"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"net"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jumpserver/koko/pkg/logger"
)

const managedAccount = "JumpVNCUser"

func prepareManagedDesktop(parent context.Context, client *ssh.Client, password, subsystem string) (bool, error) {
	ctx, cancel := context.WithTimeout(parent, 75*time.Second)
	defer cancel()
	// SSH channel requests have no deadlines, including during a Windows console switch.
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	offerTimeout := time.AfterFunc(miniTimeout, func() { _ = client.Close() })
	managed, account, err := client.SendRequest("windows-managed-account@jumpvnc", true, nil)
	offerTimeout.Stop()
	if err != nil || !managed {
		return false, err
	}
	if string(account) != managedAccount {
		return false, errors.New("SVNC Agent offered an unexpected managed account")
	}
	ch, err := authenticatedDesktop(client, nil, password, subsystem)
	if err != nil {
		return false, err
	}
	defer ch.Close()
	active, err := managedAccountActive(ch)
	if err != nil || active {
		if active {
			logger.Info("SVNC managed desktop account already active")
		}
		return active, err
	}
	ready, err := ch.SendRequest("windows-login-ready@jumpvnc", true, nil)
	if err != nil || !ready {
		return false, errors.New("SVNC Agent is not ready to switch the Windows console to its managed account")
	}
	ok, submitErr := ch.SendRequest("windows-managed-login@jumpvnc", true, nil)
	if submitErr == nil && !ok {
		return false, errors.New("SVNC Agent declined managed Windows login")
	}
	// A lost reply during a console switch is ambiguous. Only confirm on fresh
	// authenticated channels; never submit a second login.
	_ = ch.Close()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("confirm SVNC managed Windows account: %w", ctx.Err())
		case <-ticker.C:
			next, err := authenticatedDesktop(client, nil, password, subsystem)
			if err != nil {
				if errors.Is(err, errVNCAuth) {
					return false, err
				}
				continue
			}
			active, err := managedAccountActive(next)
			_ = next.Close()
			if err == nil && active {
				logger.Info("SVNC managed Windows login confirmed after console switch")
				return true, nil
			}
		}
	}
}

func managedAccountActive(ch ssh.Channel) (bool, error) {
	ok, err := ch.SendRequest("windows-login-supported@jumpvnc", true, nil)
	if err != nil || !ok {
		return false, errors.New("SVNC Agent did not confirm Windows login support on the authenticated desktop channel")
	}
	return ch.SendRequest("windows-login-active@jumpvnc", true, ssh.Marshal(struct{ Account string }{managedAccount}))
}

// Hold guacd's SecurityResult until the Agent confirms the account on this
// exact display channel, even if the console changed after initial sign-in.
func openConfirmedDesktop(client *ssh.Client, peer net.Conn, subsystem string) (io.ReadWriteCloser, error) {
	ch, err := authenticatedDesktop(client, peer, "", subsystem)
	if err != nil {
		return nil, err
	}
	active, err := managedAccountActive(ch)
	if err != nil || !active {
		_ = ch.Close()
		return nil, errors.New("SVNC managed account is not active on the display channel")
	}
	if _, err = peer.Write([]byte{0, 0, 0, 0}); err != nil {
		_ = ch.Close()
		return nil, err
	}
	logger.Info("SVNC managed account confirmed on guacd display channel")
	return ch, nil
}

var errVNCAuth = errors.New("SVNC managed desktop VNC authentication failed")

func openDesktopChannel(client *ssh.Client, subsystem string) (ssh.Channel, error) {
	ch, requests, err := client.OpenChannel("session", nil)
	if err != nil {
		return nil, err
	}
	go ssh.DiscardRequests(requests)
	ok, err := ch.SendRequest("subsystem", true, ssh.Marshal(struct{ Name string }{subsystem}))
	if err != nil || !ok {
		_ = ch.Close()
		return nil, errors.New("SVNC Agent declined the native VNC subsystem")
	}
	return ch, nil
}

func authenticatedDesktop(client *ssh.Client, peer io.ReadWriter, password, subsystem string) (ssh.Channel, error) {
	ch, err := openDesktopChannel(client, subsystem)
	if err != nil {
		return nil, err
	}
	if err := authenticateRFB(ch, peer, password); err != nil {
		_ = ch.Close()
		return nil, err
	}
	return ch, nil
}

// The Agent's managed-login proof requires RFB 3.8 with mandatory VNCAuth.
// During sign-in Koko is the client. On the final display guacd answers the
// Agent's own challenge; no framebuffer or client input is relayed here.
func authenticateRFB(agent io.ReadWriter, peer io.ReadWriter, password string) error {
	for _, step := range []struct{ offer, reply string }{
		{"RFB 003.008\n", "RFB 003.008\n"}, {"\x01\x02", "\x02"},
	} {
		offer := make([]byte, len(step.offer))
		if _, err := io.ReadFull(agent, offer); err != nil {
			return err
		}
		if string(offer) != step.offer {
			return errors.New("SVNC managed login requires RFB 3.8 with mandatory VNCAuth")
		}
		reply := []byte(step.reply)
		if peer != nil {
			if _, err := peer.Write(offer); err != nil {
				return err
			}
			if _, err := io.ReadFull(peer, reply); err != nil {
				return err
			}
			if string(reply) != step.reply {
				return errors.New("guacd did not negotiate managed SVNC authentication")
			}
		}
		if _, err := agent.Write(reply); err != nil {
			return err
		}
	}
	var response [16]byte
	defer clear(response[:])
	if _, err := io.ReadFull(agent, response[:]); err != nil {
		return err
	}
	if peer != nil {
		if _, err := peer.Write(response[:]); err != nil {
			return err
		}
		if _, err := io.ReadFull(peer, response[:]); err != nil {
			return err
		}
	} else {
		var key [8]byte
		for i := 0; i < len(key) && i < len(password); i++ {
			key[i] = bits.Reverse8(password[i])
		}
		cipher, err := des.NewCipher(key[:]) // DES with reversed key bits is required by VNCAuth.
		clear(key[:])
		if err != nil {
			return err
		}
		cipher.Encrypt(response[:8], response[:8])
		cipher.Encrypt(response[8:], response[8:])
	}
	if _, err := agent.Write(response[:]); err != nil {
		return err
	}
	var result [4]byte
	if _, err := io.ReadFull(agent, result[:]); err != nil {
		return err
	}
	if result != [4]byte{} {
		return errVNCAuth
	}
	return nil
}
