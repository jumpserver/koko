package session

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jumpserver-dev/sdk-go/service"
)

func TestSVNCRedeemsSelectedSSHAccount(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{
		{"authorized", http.StatusOK},
		{"denied", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case service.TerminalConfigURL:
					_, _ = w.Write([]byte("{}"))
				case service.SuperConnectTokenSecretURL:
					var request struct {
						ExpireNow bool `json:"expire_now"`
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
						return
					}
					if !request.ExpireNow {
						_, _ = w.Write([]byte(`{"protocol":"svnc","actions":[{"value":"connect"}],"account":{"username":"desktop","secret":"vnc-secret"}}`))
						return
					}
					w.WriteHeader(tc.code)
					_, _ = w.Write([]byte(`{"svnc":{"ssh_username":"transport","ssh_private_key":"agent-key","vnc_port":5903}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(core.Close)
			jms, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
			if err != nil {
				t.Fatal(err)
			}
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			sess, err := (&Server{JmsService: jms}).CreatByToken(ctx, "test-token")
			if tc.code != http.StatusOK {
				if !errors.Is(err, ErrAPIService) {
					t.Fatalf("expected redemption failure, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if sess.SVNC == nil || sess.SVNC.SSHUsername != "transport" || sess.SVNC.SSHPrivateKey != "agent-key" || sess.SVNC.VNCPort != 5903 ||
				sess.Account.Username != "desktop" || sess.Account.Secret != "vnc-secret" {
				t.Fatal("selected SSH account or desktop credentials do not match the token")
			}
		})
	}
}
