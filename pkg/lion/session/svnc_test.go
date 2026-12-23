package session

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jumpserver/koko/pkg/lion/gateway"
	"github.com/jumpserver/koko/sdk-go/service"
)

func TestSVNCRedeemsSelectedSSHAccount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		redeem  bool
		wantErr error
	}{
		{"authorized", http.StatusOK, false, nil},
		{"denied", http.StatusForbidden, false, ErrAPIService},
		{"invalid credentials on inspection", http.StatusBadRequest, false, gateway.ErrSVNCAuth},
		{"invalid credentials on redemption", http.StatusBadRequest, true, gateway.ErrSVNCAuth},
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
					if tc.code == http.StatusBadRequest && request.ExpireNow == tc.redeem {
						w.WriteHeader(tc.code)
						_, _ = w.Write([]byte(`{"code":"svnc_invalid_credentials","detail":"invalid account"}`))
						return
					}
					if !request.ExpireNow {
						_, _ = w.Write([]byte(`{"protocol":"svnc","actions":[{"value":"connect"}],"account":{"username":"vncuser","secret":"stale-password-before-redemption"}}`))
						return
					}
					w.WriteHeader(tc.code)
					_, _ = w.Write([]byte(`{"account":{"username":"vncuser","secret":"test-access-password-A"},"svnc":{"ssh_username":"vncuser","vnc_password":"rFb12345","vnc_port":5903}}`))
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
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if sess.SVNC == nil || sess.SVNC.SSHUsername != "vncuser" || sess.SVNC.VNCPassword != "rFb12345" || sess.SVNC.VNCPort != 5903 ||
				sess.Account.Username != "vncuser" || sess.Account.Secret != "test-access-password-A" {
				t.Fatal("selected SSH account or desktop credentials do not match the token")
			}
		})
	}
}
