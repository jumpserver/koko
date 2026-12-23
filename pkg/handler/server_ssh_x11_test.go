package handler

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	gossh "golang.org/x/crypto/ssh"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/x11"
)

func startX11TestServer(t *testing.T, handler ssh.Handler) *net.TCPAddr {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &ssh.Server{Handler: handler, MaxTimeout: 10 * time.Second,
		ChannelHandlers: map[string]ssh.ChannelHandler{"session": x11.SessionHandler}}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		if err := <-done; err != ssh.ErrServerClosed {
			t.Errorf("SSH server stopped: %v", err)
		}
	})
	return ln.Addr().(*net.TCPAddr)
}

func TestDirectX11Forwarding(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	prev := config.GlobalConfig
	config.GlobalConfig = &config.Config{EnableVscodeSupport: true, ReuseConnection: true, SSHTimeout: 5}
	t.Cleanup(func() { config.GlobalConfig = prev })
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"session","TERMINAL_REPLAY_STORAGE":{"TYPE":"null"}}`)
	}))
	t.Cleanup(core.Close)
	jms, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	check(err)
	koko := &Server{jmsService: jms, vscodeClients: make(map[string][]*vscodeReq)}
	koko.UpdateTerminalConfig(model.TerminalConfig{CommandStorage: model.CommandConfig{TypeName: "null"}})
	prior := &vscodeReq{reqId: "transport"}
	koko.addVSCodeReq(prior)
	older := &vscodeReq{reqId: prior.reqId, forwardX11: true}

	asset := startX11TestServer(t, func(s ssh.Session) {
		// A sibling channel exits while this channel still owns forwarding.
		koko.deleteVSCodeReq(older)
		req := koko.getVSCodeReq(prior.reqId)
		if x11.FromContext(s.Context()) == nil || req == nil || req.client == nil || req.client.KeyId != "" {
			t.Error("asset session missing X11 or dedicated forwarding client")
		}
		_, _ = io.Copy(io.Discard, s)
		fmt.Fprint(s, "ran ", s.RawCommand())
	})
	entry := startX11TestServer(t, func(s ssh.Session) {
		s.Context().SetValue(ctxID, prior.reqId)
		token := model.ConnectToken{Protocol: model.ProtocolSSH, ExpireAt: model.ExpireInfo(time.Now().Unix() + 60)}
		token.Asset = model.Asset{Address: "127.0.0.1", Protocols: []model.Protocol{{Name: model.ProtocolSSH, Port: asset.Port}}}
		koko.proxyTokenInfo(s, &token)
	})
	client, err := gossh.Dial("tcp", entry.String(), &gossh.ClientConfig{HostKeyCallback: gossh.InsecureIgnoreHostKey()})
	check(err)
	defer client.Close()
	req := x11.Request{AuthProtocol: "MIT-MAGIC-COOKIE-1", AuthCookie: "0123456789abcdef0123456789abcdef"}
	for _, cmd := range []string{"", "xclock"} {
		koko.addVSCodeReq(older)
		s, err := client.NewSession()
		check(err)
		if ok, err := s.SendRequest("x11-req", true, gossh.Marshal(req)); !ok || err != nil {
			t.Fatalf("request X11: %v", err)
		}
		var output strings.Builder
		s.Stdout = &output
		if cmd == "" {
			check(s.Shell())
			check(s.Wait())
		} else {
			check(s.Run(cmd))
		}
		if got := output.String(); got != "ran "+cmd {
			t.Fatalf("unexpected asset output %q", got)
		}
		if koko.getVSCodeReq(prior.reqId) != prior {
			t.Fatal("X11 channel removed another session's port forwarding")
		}
	}
}
