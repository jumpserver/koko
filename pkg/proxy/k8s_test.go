package proxy

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
)

func TestK8sGatewayTLS(t *testing.T) {
	const host = "example.com" // DNS name on httptest's certificate.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS.ServerName != host {
			t.Errorf("unexpected SNI %q", r.TLS.ServerName)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"SelfSubjectAccessReview","apiVersion":"authorization.k8s.io/v1"}`))
	}))
	defer server.Close()
	auth := &model.ConnectToken{Asset: model.Asset{Address: "https://" + host}}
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
		if err != nil || cli.ServerName != host || cli.Insecure != tc.skip || cli.Host != server.URL {
			t.Fatalf("%v: unexpected kubectl TLS settings: %v", tc.setting, err)
		}
		err = srvconn.ValidateK8sUserToken(cfg)
		var certErr *tls.CertificateVerificationError
		if (tc.skip && err != nil) || (!tc.skip && !errors.As(err, &certErr)) {
			t.Fatalf("%v: unexpected client-go result: %v", tc.setting, err)
		}
		if tc.skip {
			continue
		}
		_, err = srvconn.NewContainerConnection(cfg, srvconn.ContainerNamespace("default"), srvconn.ContainerPodName("app"))
		if err == nil || !strings.HasPrefix(err.Error(), "tls: failed to verify certificate:") {
			t.Fatalf("expected container certificate error, got %v", err)
		}
		checkK8sGatewayHostname(t, server.Certificate(), cfg, cli)
	}
}

func checkK8sGatewayHostname(t *testing.T, cert *x509.Certificate, clients ...*rest.Config) {
	t.Helper()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	for _, client := range clients {
		client.CAData = ca
		if err := srvconn.ValidateK8sUserToken(client); err != nil {
			t.Fatalf("trusted gateway connection failed: %v", err)
		}
		client.ServerName = "mismatch.invalid"
		var mismatch x509.HostnameError
		if err := srvconn.ValidateK8sUserToken(client); !errors.As(err, &mismatch) {
			t.Fatalf("expected hostname mismatch, got %v", err)
		}
	}
}

func TestK8sRejectsInvalidCertificateSetting(t *testing.T) {
	auth := &model.ConnectToken{Asset: model.Asset{Address: "https://example.com"}}
	for _, value := range []any{nil, "false", 0} {
		auth.Platform.Protocols = model.PlatformProtocols{{
			Protocol: model.Protocol{Name: "k8s"}, Setting: map[string]any{"allow_invalid_cert": value},
		}}
		if _, err := k8sConfig(auth, nil); err == nil {
			t.Errorf("accepted non-boolean allow_invalid_cert %v", value)
		}
	}
}

func TestK8sTLSSelectsOriginalServerPort(t *testing.T) {
	permissive := model.PlatformProtocol{
		Protocol: model.Protocol{Name: "k8s", Port: 443}, Setting: map[string]any{"allow_invalid_cert": true},
	}
	strict := model.PlatformProtocol{
		Protocol: model.Protocol{Name: "k8s", Port: 6443}, Setting: map[string]any{"allow_invalid_cert": false},
	}
	auth := &model.ConnectToken{}
	for _, protocols := range []model.PlatformProtocols{{permissive, strict}, {strict, permissive}} {
		auth.Platform.Protocols = protocols
		for _, tc := range []struct {
			address string
			skip    bool
		}{{"https://cluster.invalid:6443", false}, {"https://cluster.invalid", true}} {
			auth.Asset.Address = tc.address
			cfg, err := k8sConfig(auth, &net.TCPAddr{Port: 443})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Insecure != tc.skip {
				t.Fatalf("%s: expected insecure=%t", tc.address, tc.skip)
			}
		}
		auth.Asset.Address = "https://cluster.invalid:8443"
		if _, err := k8sConfig(auth, nil); err == nil {
			t.Fatal("accepted conflicting policies without a matching port")
		}
	}
	auth.Asset.Address = "https://cluster.invalid:8443"
	auth.Platform.Protocols = model.PlatformProtocols{strict}
	if cfg, err := k8sConfig(auth, nil); err != nil || cfg.Insecure {
		t.Fatalf("asset port override lost its only verification policy: %v", err)
	}
	permissive.Port = strict.Port
	auth.Platform.Protocols = model.PlatformProtocols{permissive, strict}
	auth.Asset.Address = "https://cluster.invalid:6443"
	if _, err := k8sConfig(auth, nil); err == nil {
		t.Fatal("accepted conflicting policies on the same port")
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
