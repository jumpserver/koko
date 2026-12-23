package proxy

import (
	"errors"
	"net"
	"regexp/syntax"
	"testing"

	"github.com/gliderlabs/ssh"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
)

type telnetTestUserConn struct {
	UserConnection
	id  string
	pty ssh.Pty
}

func (c *telnetTestUserConn) ID() string {
	return c.id
}

func (c *telnetTestUserConn) Pty() ssh.Pty {
	return c.pty
}

func (c *telnetTestUserConn) Write(p []byte) (int, error) {
	return len(p), nil
}

func TestGetTelnetConnReturnsErrorOnInvalidPromptRegex(t *testing.T) {
	prevCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{SSHTimeout: 15}
	t.Cleanup(func() {
		config.GlobalConfig = prevCfg
	})

	cases := []struct {
		name    string
		setting map[string]any
	}{
		{
			name:    "invalid username prompt regex",
			setting: map[string]any{"username_prompt": "[invalid"},
		},
		{
			name:    "invalid password prompt regex",
			setting: map[string]any{"password_prompt": "(unclosed"},
		},
		{
			name:    "invalid success prompt regex",
			setting: map[string]any{"success_prompt": "*bad"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := &Server{
				UserConn: &telnetTestUserConn{
					id:  "test-telnet-conn",
					pty: ssh.Pty{Window: ssh.Window{Width: 80, Height: 24}},
				},
				account: &model.Account{
					BaseAccount: model.BaseAccount{
						Username: "alice",
						Secret:   "secret",
					},
				},
				connOpts: &ConnectionOptions{
					authInfo: &model.ConnectToken{
						Protocol: srvconn.ProtocolTELNET,
						Asset: model.Asset{
							Address:   "127.0.0.1",
							Protocols: []model.Protocol{{Name: srvconn.ProtocolTELNET, Port: 23}},
						},
						Platform: model.Platform{
							Protocols: model.PlatformProtocols{{
								Protocol: model.Protocol{Name: srvconn.ProtocolTELNET, Port: 23},
								Setting:  tc.setting,
							}},
						},
					},
				},
			}

			telnetConn, err := server.getTelnetConn()
			var telnetSyntaxErr *syntax.Error
			if !errors.As(err, &telnetSyntaxErr) {
				t.Fatalf("getTelnetConn() err = %v, want *syntax.Error for %s", err, tc.name)
			}
			if telnetConn != nil {
				t.Fatalf("getTelnetConn() returned non-nil conn %v alongside error %v", telnetConn, err)
			}

			srvConn, err := server.getServerConn(nil)
			var srvSyntaxErr *syntax.Error
			if !errors.As(err, &srvSyntaxErr) {
				t.Fatalf("getServerConn() err = %v, want *syntax.Error for %s", err, tc.name)
			}
			if srvConn != nil {
				t.Fatalf("getServerConn() returned non-nil interface %#v alongside error %v", srvConn, err)
			}
		})
	}
}

func TestGetTelnetConnReturnsNilInterfaceOnDialError(t *testing.T) {
	prevCfg := config.GlobalConfig
	config.GlobalConfig = &config.Config{SSHTimeout: 1}
	t.Cleanup(func() {
		config.GlobalConfig = prevCfg
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to allocate loopback port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()

	server := &Server{
		UserConn: &telnetTestUserConn{
			id:  "test-telnet-dial-err",
			pty: ssh.Pty{Window: ssh.Window{Width: 80, Height: 24}},
		},
		account: &model.Account{
			BaseAccount: model.BaseAccount{
				Username: "alice",
				Secret:   "secret",
			},
		},
		connOpts: &ConnectionOptions{
			authInfo: &model.ConnectToken{
				Protocol: srvconn.ProtocolTELNET,
				Asset: model.Asset{
					Address:   "127.0.0.1",
					Protocols: []model.Protocol{{Name: srvconn.ProtocolTELNET, Port: port}},
				},
			},
		},
	}

	telnetConn, err := server.getTelnetConn()
	if err == nil {
		t.Fatal("getTelnetConn() expected dial error, got nil")
	}
	if telnetConn != nil {
		t.Fatalf("getTelnetConn() returned non-nil interface %#v alongside error %v", telnetConn, err)
	}

	srvConn, err := server.getServerConn(nil)
	if err == nil {
		t.Fatal("getServerConn() expected dial error, got nil")
	}
	if srvConn != nil {
		t.Fatalf("getServerConn() returned non-nil interface %#v alongside error %v", srvConn, err)
	}
}
