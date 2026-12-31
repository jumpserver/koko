package proxy

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/tools/clientcmd"

	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
)

func TestK8sGatewayTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"SelfSubjectAccessReview","apiVersion":"authorization.k8s.io/v1"}`))
	}))
	defer server.Close()
	auth := &model.ConnectToken{Asset: model.Asset{Address: "https://cluster.example.com"}}
	for _, tc := range []struct {
		setting map[string]any
		skip    bool
	}{
		{nil, true},
		{map[string]any{"allow_invalid_cert": false}, false},
		{map[string]any{"allow_invalid_cert": true}, true},
	} {
		auth.Platform.Protocols = model.PlatformProtocols{{Protocol: model.Protocol{Name: "k8s"}, Setting: tc.setting}}
		cfg, err := k8sConfig(auth, server.Listener.Addr().(*net.TCPAddr))
		if err != nil {
			t.Fatal(err)
		}
		data, err := srvconn.KubeConfigBytes(cfg, "default")
		if err != nil {
			t.Fatal(err)
		}
		cli, err := clientcmd.RESTConfigFromKubeConfig(data)
		if err != nil || cli.ServerName != "cluster.example.com" || cli.Insecure != tc.skip || cli.Host != server.URL {
			t.Fatalf("%v: unexpected kubectl TLS settings: %v", tc.setting, err)
		}
		err = srvconn.ValidateK8sUserToken(cfg)
		var certErr *tls.CertificateVerificationError
		if (tc.skip && err != nil) || (!tc.skip && !errors.As(err, &certErr)) {
			t.Fatalf("%v: unexpected client-go result: %v", tc.setting, err)
		}
		if !tc.skip {
			_, err = srvconn.NewContainerConnection(cfg, srvconn.ContainerNamespace("default"), srvconn.ContainerPodName("app"))
			if err == nil || !strings.HasPrefix(err.Error(), "tls: failed to verify certificate:") {
				t.Fatalf("expected container certificate error, got %v", err)
			}
		}
	}
}

func TestK8sVerificationRequiresHTTPS(t *testing.T) {
	auth := &model.ConnectToken{Asset: model.Asset{Address: "http://example.com"}}
	auth.Platform.Protocols = model.PlatformProtocols{{
		Protocol: model.Protocol{Name: "k8s"}, Setting: map[string]any{"allow_invalid_cert": false},
	}}
	if _, err := k8sConfig(auth, nil); err == nil {
		t.Fatal("accepted HTTP with certificate verification enabled")
	}
}
