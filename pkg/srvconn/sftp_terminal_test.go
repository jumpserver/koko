package srvconn

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/gliderlabs/ssh"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"
)

func TestTerminalSFTPChannelLifetime(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &ssh.Server{
		KeyboardInteractiveHandler: func(_ ssh.Context, ask gossh.KeyboardInteractiveChallenge) error {
			answers, err := ask("", "", []string{"OTP"}, []bool{false})
			if err != nil || len(answers) != 1 || answers[0] != "approved" {
				return errors.New("second factor required")
			}
			return nil
		},
		Handler: func(s ssh.Session) { _, _ = s.Write([]byte("alive")) },
		SubsystemHandlers: map[string]ssh.SubsystemHandler{"sftp": func(s ssh.Session) {
			files := sftp.NewRequestServer(s, sftp.InMemHandler())
			defer files.Close()
			_ = files.Serve()
		}},
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-done; !errors.Is(err, ssh.ErrServerClosed) {
			t.Errorf("SSH server stopped: %v", err)
		}
	})

	challenges := 0
	client, err := NewSSHClient(SSHClientHost("127.0.0.1"), SSHClientPort(listener.Addr().(*net.TCPAddr).Port),
		SSHClientUsername("user"), SSHClientKeyboardAuth(func(_, _ string, _ []string, _ []bool) ([]string, error) {
			challenges++
			return []string{"approved"}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	terminal, err := client.AcquireSession()
	if err != nil {
		t.Fatal(err)
	}
	defer client.ReleaseSession(terminal)

	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	asset := &AssetDir{terminalSSHClient: client, connectContext: parent, detailAsset: &model.PermAsset{},
		user: &model.User{}, opts: folderOptions{terminalCfg: &model.TerminalConfig{}}}
	openPanel := func() *SftpConn {
		t.Helper()
		panel, err := asset.getNewSftpConn(&model.ConnectToken{}, &model.PermAccount{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = panel.client.ReadDir("/"); err != nil {
			t.Fatal(err)
		}
		return panel
	}
	openPanel().Close()
	panel := openPanel()
	cancel()
	if err = panel.client.Wait(); err == nil {
		t.Fatal("expected the file channel to close with its terminal")
	}
	panel.Close()
	if output, err := terminal.Output("status"); err != nil || string(output) != "alive" {
		t.Fatalf("closing file channels affected the original SSH channel: %q, %v", output, err)
	}
	if challenges != 1 || client.RefCount() != 1 {
		t.Fatalf("authentication challenges = %d, remaining channels = %d", challenges, client.RefCount())
	}
}
