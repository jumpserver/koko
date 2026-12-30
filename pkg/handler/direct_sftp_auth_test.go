package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"

	"github.com/jumpserver/koko/pkg/config"
)

// An upstream version bump can bypass the versioned replacement in go.mod.
func TestSFTPServerWorkerCount(t *testing.T) {
	if sftp.SftpServerWorkerCount != 32 {
		t.Fatalf("SFTP workers = %d, want 32", sftp.SftpServerWorkerCount)
	}
}

// Exercise both SSH handshakes and the SFTP subsystem. Core is the only
// external service replaced here.
func TestDirectSFTPInteractive(t *testing.T) {
	listen := func(srv *ssh.Server) net.Listener {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ln) }()
		t.Cleanup(func() {
			_ = srv.Close()
			if err := <-done; !errors.Is(err, ssh.ErrServerClosed) {
				t.Errorf("SSH server stopped: %v", err)
			}
		})
		return ln
	}
	var attempts atomic.Int32
	var passwordOnly, revoked, expired, platformMFA, slowOTP atomic.Bool
	asset := &ssh.Server{
		PasswordHandler: func(_ ssh.Context, pwd string) error {
			if passwordOnly.Load() && pwd == "stored" {
				return nil
			}
			return errors.New("interactive authentication required")
		},
		KeyboardInteractiveHandler: func(_ ssh.Context, ask gossh.KeyboardInteractiveChallenge) error {
			if passwordOnly.Load() {
				return errors.New("password required")
			}
			attempts.Add(1)
			answers, err := ask("asset", "login", []string{"(asset@127.0.0.1) Password:", "One-time password:"}, []bool{false, false})
			if err != nil || !slices.Equal(answers, []string{"stored", "otp"}) {
				return errors.New("bad credential")
			}
			answers, err = ask("asset", "confirm", []string{"Continue?"}, []bool{true})
			if err != nil || !slices.Equal(answers, []string{"yes"}) {
				return errors.New("confirmation required")
			}
			return nil
		},
		SubsystemHandlers: map[string]ssh.SubsystemHandler{"sftp": func(session ssh.Session) {
			server := sftp.NewRequestServer(session, sftp.InMemHandler())
			defer server.Close()
			_ = server.Serve()
		}},
	}
	target := listen(asset)

	// The SFTP token cache outlives this test's SSH servers.
	tokenID := fmt.Sprintf("target-%d", time.Now().UnixNano())
	tokenUser := "JMS-" + tokenID
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case service.UserTokenAuthURL:
			if platformMFA.Load() {
				fmt.Fprint(w, `{"token":"bearer","user":{"id":"user"}}`)
			} else {
				fmt.Fprint(w, `{"error":"mfa_required","data":{"choices":["otp"],"url":"/test-otp/"}}`)
			}
		case "/test-otp/":
			var body struct{ Code string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Code != "platform-otp" {
				http.Error(w, "invalid OTP", http.StatusUnauthorized)
				return
			}
			platformMFA.Store(true)
			fmt.Fprint(w, `{"msg":"ok"}`)
		case fmt.Sprintf(service.UserPermsAssetsURL, "user"):
			fmt.Fprint(w, `{"count":1,"results":[{"id":"host"}]}`)
		case fmt.Sprintf(service.UserPermsAssetAccountsURL, "user", "host"):
			fmt.Fprint(w, `{"id":"host","permed_accounts":[{"username":"asset","alias":"account"}],"permed_protocols":[{"name":"sftp"}]}`)
		case service.SuperConnectTokenInfoURL:
			if !platformMFA.Load() {
				t.Error("created asset token before platform MFA")
			}
			fmt.Fprintf(w, `{"id":%q}`, tokenID)
		case service.SuperConnectTokenSecretURL:
			fmt.Fprintf(w, `{"id":%q,"value":"ticket","protocol":"sftp","expire_at":%d,"user":{"id":"user"},"account":{"username":"asset","secret":"stored"},"platform":{"protocols":[{"name":"sftp","setting":{"sftp_home":"/"}}]},"asset":{"id":"host","name":"host","address":"127.0.0.1","protocols":[{"name":"sftp","port":%d}]}}`, tokenID, time.Now().Add(time.Hour).Unix(), target.Addr().(*net.TCPAddr).Port)
		case fmt.Sprintf(service.SuperConnectTokenCheckURL, tokenID):
			code := model.CodePermOk
			if revoked.Load() {
				code = model.CodePermExpired
			}
			fmt.Fprintf(w, `{"code":%q,"expired":%t}`, code, expired.Load())
		default:
			fmt.Fprint(w, `{"id":"session"}`)
		}
	}))
	defer core.Close()
	conf := config.GetConf()
	conf.ConnectionTokenReusable = true
	conf.AccessKeyFilePath = filepath.Join(t.TempDir(), "key")
	ak := model.AccessKey{ID: "id", Secret: "0123456789abcdef"}
	if err := ak.SaveToFile(conf.AccessKeyFilePath); err != nil {
		t.Fatal(err)
	}
	previous := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = previous })
	config.GlobalConfig = &conf
	jms, err := service.NewAuthJMService(service.JMSCoreHost(core.URL), service.JMSAccessKey(ak.ID, ak.Secret))
	if err != nil {
		t.Fatal(err)
	}
	koko := &Server{jmsService: jms}
	koko.UpdateTerminalConfig(model.TerminalConfig{PasswordAuth: true})
	server := &ssh.Server{PasswordHandler: koko.PasswordAuth, SubsystemHandlers: map[string]ssh.SubsystemHandler{"sftp": koko.SFTPHandler}}
	entry := listen(server)
	dial := func(user, ticket, otp string) (*gossh.Client, error) {
		return gossh.Dial("tcp", entry.Addr().String(), &gossh.ClientConfig{
			User: user, HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second,
			Auth: []gossh.AuthMethod{gossh.Password(ticket), gossh.KeyboardInteractive(func(_, _ string, questions []string, echo []bool) ([]string, error) {
				switch {
				case slices.Equal(questions, []string{"[OTP Code]: "}) && slices.Equal(echo, []bool{true}):
					return []string{"platform-otp"}, nil
				case slices.Equal(questions, []string{"One-time password:"}) && slices.Equal(echo, []bool{false}):
					if slowOTP.Load() {
						time.Sleep(1100 * time.Millisecond)
					}
					return []string{otp}, nil
				case slices.Equal(questions, []string{"Continue?"}) && slices.Equal(echo, []bool{true}):
					return []string{"yes"}, nil
				}
				return nil, fmt.Errorf("unexpected questions %v", questions)
			})},
		})
	}
	if client, err := dial(tokenUser, "invalid", "otp"); err == nil {
		client.Close()
		t.Fatal("accepted invalid JumpServer token")
	}
	if attempts.Load() != 0 {
		t.Fatal("connected to asset before user authentication")
	}
	if client, err := dial(tokenUser, "ticket", "wrong"); err == nil {
		client.Close()
		t.Fatal("accepted invalid asset OTP")
	}
	// Answering the asset slower than SSHTimeout must still succeed.
	conf.SSHTimeout = 1
	slowOTP.Store(true)
	// Core has already consumed a one-time token when it checks this login.
	expired.Store(true)
	client, err := dial(tokenUser, "ticket", "otp")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	slowOTP.Store(false)
	for range 2 {
		files, err := sftp.NewClient(client)
		if err != nil {
			t.Fatal(err)
		}
		_, err = files.ReadDir("/")
		files.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("got %d asset handshakes, want one failed and one shared", got)
	}
	if other, err := dial(tokenUser, "ticket", "otp"); err == nil {
		other.Close()
		t.Fatal("accepted an expired token from the SFTP cache on a new SSH connection")
	}
	expired.Store(false)
	revoked.Store(true)
	if files, err := sftp.NewClient(client); err == nil {
		files.Close()
		t.Fatal("opened another SFTP channel after token revocation")
	}
	revoked.Store(false)

	named, err := dial("user@sftp@asset@127.0.0.1", "password", "otp")
	if err != nil {
		t.Fatalf("platform MFA followed by asset OTP: %v", err)
	}
	named.Close()

	passwordOnly.Store(true)
	noninteractive := &gossh.ClientConfig{
		User: tokenUser, HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second,
		Auth: []gossh.AuthMethod{gossh.Password("ticket")},
	}
	batch, err := gossh.Dial("tcp", entry.Addr().String(), noninteractive)
	if err != nil {
		t.Fatalf("noninteractive SFTP login: %v", err)
	}
	batch.Close()

	// An unreachable asset leaves error reporting to SFTPHandler.
	_ = asset.Close()
	down, err := gossh.Dial("tcp", entry.Addr().String(), noninteractive)
	if err != nil {
		t.Fatalf("login with unreachable asset: %v", err)
	}
	down.Close()
}
