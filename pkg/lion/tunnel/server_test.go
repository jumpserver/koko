package tunnel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/lion/session"
	"github.com/jumpserver/koko/sdk-go/model"
)

func TestForwardingFailure(t *testing.T) {
	for _, protocol := range []string{session.TypeRDP, session.TypeVNC, ""} {
		sess := &session.TunnelSession{ID: "test", Protocol: protocol}
		ins, msg := forwardingFailure(sess, context.DeadlineExceeded)
		if ins != ErrGatewayFailed || msg != "Start domain gateway err: context deadline exceeded" {
			t.Errorf("%q: got %v, %q", protocol, ins, msg)
		}
	}
	sess := &session.TunnelSession{ID: "test", Protocol: session.TypeSVNC}
	ins, msg := forwardingFailure(sess, context.DeadlineExceeded)
	if ins.msg != "SVNC-1002" || msg != "Session test: forwarding failed (SVNC-1002): context deadline exceeded" {
		t.Errorf("svnc: got %v, %q", ins, msg)
	}
}

func TestFileTransferRequiresPermission(t *testing.T) {
	user := &model.User{ID: "user"}
	cache := NewLocalTunnelLocalCache()
	cache.Tunnels["tunnel"] = &Connection{Sess: &session.TunnelSession{
		User: user, ActionPerm: &session.ActionPermission{},
	}}
	server := GuacamoleTunnelServer{Cache: &GuaTunnelCacheManager{GuaTunnelCache: cache}}
	for name, handler := range map[string]gin.HandlerFunc{"download": server.DownloadFile, "upload": server.UploadFile} {
		t.Run(name, func(t *testing.T) {
			response := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(response)
			ctx.Set(config.GinCtxUserKey, user)
			ctx.Params = gin.Params{{Key: "tid", Value: "tunnel"}}
			handler(ctx)
			if response.Code != http.StatusForbidden {
				t.Fatalf("got %d, want 403", response.Code)
			}
		})
	}
}
