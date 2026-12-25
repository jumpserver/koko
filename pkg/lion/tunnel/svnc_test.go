package tunnel

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	glider "github.com/gliderlabs/ssh"
	"github.com/jumpserver/koko/pkg/lion/gateway"
	"github.com/jumpserver/koko/pkg/lion/guacd"
	"github.com/jumpserver/koko/pkg/lion/session"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func TestSVNCDesktopAndFiles(t *testing.T) {
	testSVNCDesktopAndFiles(t, false)
}

func TestConfirmedSVNCDesktopAndFiles(t *testing.T) {
	testSVNCDesktopAndFiles(t, true)
}

func testSVNCDesktopAndFiles(t *testing.T, confirmation bool) {
	const fileTicket = "single-session-file-password"
	var view atomic.Bool
	_, identity, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(identity)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(identity, "")
	if err != nil {
		t.Fatal(err)
	}
	privateKey := string(pem.EncodeToMemory(block))
	publicKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	_, jumpIdentity, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jumpSigner, err := ssh.NewSignerFromKey(jumpIdentity)
	if err != nil {
		t.Fatal(err)
	}
	desktop := listenLoopback(t)
	go func() {
		for {
			c, e := desktop.Accept()
			if e != nil {
				return
			}
			_, _ = io.WriteString(c, "RFB 003.008\n")
			c.Close()
		}
	}()
	agent := listenLoopback(t)
	jump := listenLoopback(t)
	desktopOnly := listenLoopback(t)
	var agentServer *glider.Server
	for _, server := range []struct {
		listen  net.Listener
		allowed string
		agent   bool
	}{{agent, desktop.Addr().String(), true}, {jump, agent.Addr().String(), false}, {desktopOnly, desktop.Addr().String(), false}} {
		srv := &glider.Server{
			PasswordHandler: func(c glider.Context, password string) error {
				if server.listen != jump && c.User() == "vncuser" && (password == "test-access-password-A" || (confirmation && server.agent && password == fileTicket)) {
					return nil
				}
				return errors.New("invalid access password")
			},
			PublicKeyHandler: func(c glider.Context, key glider.PublicKey) error {
				if server.listen == jump && c.User() == "test" && glider.KeysEqual(key, signer.PublicKey()) {
					return nil
				}
				return errors.New("invalid test identity")
			},
			HostSigners:     []glider.Signer{signer},
			ChannelHandlers: map[string]glider.ChannelHandler{"session": glider.DefaultSessionHandler, "direct-tcpip": glider.DirectTCPIPHandler},
			LocalPortForwardingCallback: func(_ glider.Context, host string, port uint32) bool {
				return net.JoinHostPort(host, strconv.Itoa(int(port))) == server.allowed
			},
		}
		if server.listen == jump {
			srv.HostSigners = []glider.Signer{jumpSigner}
		}
		if server.agent {
			agentServer = srv
			if confirmation {
				srv.Version = "JumpVNC_confirm_30"
				srv.RequestHandlers = map[string]glider.RequestHandler{
					"svnc-confirm@jumpvnc": func(glider.Context, *glider.Server, *ssh.Request) (bool, []byte) {
						if view.Load() {
							return true, []byte("view")
						}
						return true, []byte("control")
					},
					"svnc-file-ticket@jumpvnc": func(glider.Context, *glider.Server, *ssh.Request) (bool, []byte) {
						if view.Load() {
							t.Error("view session requested file access")
							return false, nil
						}
						return true, []byte(fileTicket)
					},
				}
			}
			srv.SubsystemHandlers = map[string]glider.SubsystemHandler{"sftp": func(s glider.Session) {
				files := sftp.NewRequestServer(s, sftp.InMemHandler())
				defer files.Close()
				_ = files.Serve()
			}}
		}
		done := make(chan error, 1)
		go func() { done <- srv.Serve(server.listen) }()
		t.Cleanup(func() {
			srv.Close()
			if err := <-done; !errors.Is(err, glider.ErrServerClosed) {
				t.Errorf("SSH server stopped: %v", err)
			}
		})
	}
	for _, useGateway := range []bool{false, true} {
		t.Run(fmt.Sprintf("gateway=%v", useGateway), func(t *testing.T) {
			sess := session.TunnelSession{
				SVNC:       &session.SVNCSettings{SSHUsername: "vncuser", VNCPassword: "rFb12345", VNCPort: desktop.Addr().(*net.TCPAddr).Port},
				Account:    &model.Account{BaseAccount: model.BaseAccount{Username: "vncuser", Secret: "test-access-password-A"}},
				Asset:      &model.Asset{Address: "127.0.0.1", Protocols: model.Protocols{{Name: "svnc", Port: agent.Addr().(*net.TCPAddr).Port}}},
				ActionPerm: &session.ActionPermission{EnableDownload: true, EnableUpload: true},
			}
			if useGateway {
				sess.Gateway = &model.Gateway{Address: "127.0.0.1", Protocols: model.Protocols{{Name: "ssh", Port: jump.Addr().(*net.TCPAddr).Port}}, Account: model.Account{BaseAccount: model.BaseAccount{Username: "test", Secret: privateKey, SecretType: model.LabelValue{Value: "ssh_key"}}}}
			}
			conf := guacd.NewConfiguration()
			password := sess.Account.Secret
			sess.Account.Secret = "incorrect-password"
			if _, err := forwardSVNC(t.Context(), &sess, &conf, "127.0.0.1:4822"); !errors.Is(err, gateway.ErrSVNCAuth) {
				t.Fatalf("expected SVNC authentication failure, got %v", err)
			}
			sess.Account.Secret = password
			if useGateway {
				sess.Gateway.Account.Username = "wrong-user"
				if _, err := forwardSVNC(t.Context(), &sess, &conf, "127.0.0.1:4822"); err == nil || errors.Is(err, gateway.ErrSVNCAuth) {
					t.Fatalf("expected gateway failure, got %v", err)
				}
				sess.Gateway.Account.Username = "test"
			}
			if confirmation {
				view.Store(true)
				limited := guacd.NewConfiguration()
				closeView, err := forwardSVNC(t.Context(), &sess, &limited, "127.0.0.1:4822")
				if err != nil {
					t.Fatal(err)
				}
				closeView()
				view.Store(false)
				if limited.GetParameter(guacd.VNCReadOnly) != "true" || limited.GetParameter(guacd.DisableCopy) != "true" ||
					limited.GetParameter(guacd.DisablePaste) != "true" || limited.GetParameter(guacd.EnableSftp) != "false" ||
					limited.GetParameter(guacd.SftpPassword) != "" {
					t.Fatal("screen-only session allowed input, clipboard or files")
				}
			}
			stop, err := forwardSVNC(t.Context(), &sess, &conf, "127.0.0.1:4822")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(stop)
			if confirmation && conf.GetParameter(guacd.SftpPassword) != fileTicket {
				t.Fatal("guacd did not receive the one-use password")
			}
			// Match the VNC and SFTP connection parameters actually passed to guacd.
			addr := net.JoinHostPort(conf.GetParameter(guacd.Hostname), conf.GetParameter(guacd.Port))
			c, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			greeting := make([]byte, 12)
			if _, err = io.ReadFull(c, greeting); err != nil || string(greeting) != "RFB 003.008\n" {
				t.Fatalf("RFB greeting %q: %v", greeting, err)
			}
			if conf.GetParameter(guacd.VNCPassword) != "rFb12345" {
				t.Fatal("incorrect desktop password")
			}
			if conf.GetParameter(guacd.EnableSftp) != "true" {
				t.Fatal("SFTP disabled")
			}
			known := filepath.Join(t.TempDir(), "known_hosts")
			if err = os.WriteFile(known, []byte(conf.GetParameter(guacd.SftpHostKey)+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			verify, err := knownhosts.New(known)
			if err != nil {
				t.Fatal(err)
			}
			fileAddr := net.JoinHostPort(conf.GetParameter(guacd.SftpHostname), conf.GetParameter(guacd.SftpPort))
			sc, err := ssh.Dial("tcp", fileAddr, &ssh.ClientConfig{User: conf.GetParameter(guacd.SftpUsername), Auth: []ssh.AuthMethod{ssh.Password(conf.GetParameter(guacd.SftpPassword))}, HostKeyCallback: verify, Timeout: 3 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer sc.Close()
			fs, err := sftp.NewClient(sc)
			if err != nil {
				t.Fatal(err)
			}
			defer fs.Close()
			f, err := fs.Create("/check")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.Write([]byte("hello")); err != nil {
				t.Fatal(err)
			}
			if err = f.Close(); err != nil {
				t.Fatal(err)
			}
			f, err = fs.Open("/check")
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(f)
			f.Close()
			if err != nil || string(got) != "hello" {
				t.Fatalf("SFTP read: %q %v", got, err)
			}
			payload, err := json.Marshal(sess)
			if err != nil || strings.Contains(string(payload), "PRIVATE KEY") {
				t.Fatal("session exposes SVNC credentials")
			}
			// Change the host key behind the same address after the desktop handshake.
			agentServer.AddHostKey(jumpSigner)
			t.Cleanup(func() { agentServer.AddHostKey(signer) })
			if unexpected, err := ssh.Dial("tcp", fileAddr, &ssh.ClientConfig{
				User: conf.GetParameter(guacd.SftpUsername), Auth: []ssh.AuthMethod{ssh.Password(conf.GetParameter(guacd.SftpPassword))}, HostKeyCallback: verify, Timeout: 3 * time.Second,
			}); err == nil {
				unexpected.Close()
				t.Fatal("file connection accepted a different host key in the same session")
			}
			nextConf := guacd.NewConfiguration()
			nextStop, err := forwardSVNC(t.Context(), &sess, &nextConf, "127.0.0.1:4822")
			if err != nil {
				t.Fatalf("new desktop session with rotated host key: %v", err)
			}
			nextStop()
			nextKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(jumpSigner.PublicKey())))
			if !strings.HasSuffix(nextConf.GetParameter(guacd.SftpHostKey), " "+nextKey) ||
				!strings.HasSuffix(conf.GetParameter(guacd.SftpHostKey), " "+publicKey) {
				t.Fatal("file transfer did not use each desktop session's own Agent host key")
			}
			stop()
			if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				c.Close()
				t.Fatal("desktop listener still active")
			}
			if useGateway {
				if c, err := net.DialTimeout("tcp", fileAddr, time.Second); err == nil {
					c.Close()
					t.Fatal("SFTP listener still active")
				}
			}
			if !useGateway {
				sess.Asset.Protocols[0].Port = desktopOnly.Addr().(*net.TCPAddr).Port
				desktopConf := guacd.NewConfiguration()
				closeDesktop, err := forwardSVNC(t.Context(), &sess, &desktopConf, "127.0.0.1:4822")
				if err != nil {
					t.Fatal(err)
				}
				defer closeDesktop()
				if desktopConf.GetParameter(guacd.EnableSftp) == "true" {
					t.Fatal("SFTP advertised for desktop-only Agent")
				}
				c, err := net.DialTimeout("tcp", net.JoinHostPort(desktopConf.GetParameter(guacd.Hostname), desktopConf.GetParameter(guacd.Port)), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				if err := c.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Fatal(err)
				}
				if _, err = io.ReadFull(c, greeting); err != nil || string(greeting) != "RFB 003.008\n" {
					t.Fatalf("desktop-only RFB greeting %q: %v", greeting, err)
				}
				sess.Asset.Protocols[0].Port = agent.Addr().(*net.TCPAddr).Port
			}
		})
	}
}
