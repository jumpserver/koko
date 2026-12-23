package sshd

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	gossh "golang.org/x/crypto/ssh"

	"github.com/jumpserver/koko/pkg/auth"
	"github.com/jumpserver/koko/pkg/config"
)

func TestPublicKeyCompletionAfterSignature(t *testing.T) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	authorizedKey := string(gossh.MarshalAuthorizedKey(signer.PublicKey()))

	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case fmt.Sprintf(service.UserDetailURL, "user"):
			fmt.Fprint(w, `{"has_public_keys":true}`)
		case service.UserTokenAuthURL:
			var body struct {
				Password  string `json:"password"`
				PublicKey string `json:"public_key"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.PublicKey != "" && body.PublicKey != authorizedKey {
				fmt.Fprint(w, `{"error":"invalid_key"}`)
				return
			}
			fmt.Fprint(w, `{"token":"bearer","user":{"id":"user"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer core.Close()
	jms, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	conf := config.GetConf()
	conf.AccessKeyFilePath = filepath.Join(t.TempDir(), "key")
	ak := model.AccessKey{ID: "id", Secret: "0123456789abcdef"}
	if err := ak.SaveToFile(conf.AccessKeyFilePath); err != nil {
		t.Fatal(err)
	}
	previous := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = previous })
	config.GlobalConfig = &conf

	var completed atomic.Int32
	finish := func(ssh.Context, gossh.KeyboardInteractiveChallenge) error {
		completed.Add(1)
		return nil
	}
	login := auth.SSHPasswordAndPublicKeyAuth(jms, finish)
	server := &ssh.Server{
		PublicKeyHandler: func(ctx ssh.Context, key ssh.PublicKey) error {
			return login(ctx, "", string(gossh.MarshalAuthorizedKey(key)))
		},
		PasswordHandler: func(ctx ssh.Context, password string) error { return login(ctx, password, "") },
		ServerConfigCallback: func(ctx ssh.Context) *gossh.ServerConfig {
			return &gossh.ServerConfig{VerifiedPublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey, perms *gossh.Permissions, _ string) (*gossh.Permissions, error) {
				return verifiedAuthResult(ctx, perms, auth.VerifiedPublicKeyAuth(ctx, key, finish))
			}}
		},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-done; !errors.Is(err, ssh.ErrServerClosed) {
			t.Errorf("SSH server stopped: %v", err)
		}
	})
	dial := func(methods ...gossh.AuthMethod) error {
		client, err := gossh.Dial("tcp", ln.Addr().String(), &gossh.ClientConfig{User: "user@sftp@asset@host", Auth: methods, HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second})
		if err == nil {
			client.Close()
		}
		return err
	}
	probe := &probeSigner{public: signer.PublicKey()}
	if err := dial(gossh.PublicKeys(probe)); err == nil || !probe.offered.Load() || completed.Load() != 0 {
		t.Fatalf("unsigned offer: err=%v offered=%v completed=%d", err, probe.offered.Load(), completed.Load())
	}
	if err := dial(gossh.PublicKeys(signer)); err != nil || completed.Load() != 1 {
		t.Fatalf("signed key: err=%v completed=%d", err, completed.Load())
	}
	conf.ForceMultiAuth = true
	if err := dial(gossh.PublicKeys(signer)); err == nil || completed.Load() != 1 {
		t.Fatalf("missing second factor: err=%v completed=%d", err, completed.Load())
	}
	if err := dial(gossh.PublicKeys(signer), gossh.Password("password")); err != nil || completed.Load() != 2 {
		t.Fatalf("key and password: err=%v completed=%d", err, completed.Load())
	}
}

type probeSigner struct {
	public  gossh.PublicKey
	offered atomic.Bool
}

func (s *probeSigner) PublicKey() gossh.PublicKey { return s.public }
func (s *probeSigner) Sign(_ io.Reader, _ []byte) (*gossh.Signature, error) {
	s.offered.Store(true)
	return nil, errors.New("unsigned test offer")
}
