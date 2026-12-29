package webproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jumpserver/koko/pkg/auth"
	"github.com/jumpserver/koko/sdk-go/model"
)

func TestTargetPolicyWithAllowlist(t *testing.T) {
	script := webLoginConfig{Autofill: "script", Script: []webLoginStep{
		{Step: 1, Command: "open", Origin: "http://app.example.com:8080", Value: "https://sso.example.com:8443/login"},
	}}
	policy := newTargetPolicy(
		"http://app.example.com:8080",
		[]string{
			"https://allowed.example.com",
			"http://[fd00::2]:8081",
			"noscheme.example.com",
			"noscheme-port.example.com:9443",
			"fd00::3",
		},
		script,
	)

	allowed := []proxyRequestTarget{
		{scheme: "http", host: "app.example.com", port: "8080"},
		{scheme: "http", host: "app.example.com", port: "8080", connect: true},
		{scheme: "https", host: "allowed.example.com", port: "443"},
		{host: "allowed.example.com", port: "443", connect: true},
		{scheme: "https", host: "sso.example.com", port: "8443"},
		{host: "sso.example.com", port: "8443", connect: true},
		{scheme: "http", host: "fd00::2", port: "8081"},
		{scheme: "http", host: "noscheme.example.com", port: "80"},
		{scheme: "https", host: "noscheme.example.com", port: "443"},
		{host: "noscheme.example.com", port: "80", connect: true},
		{host: "noscheme.example.com", port: "443", connect: true},
		{scheme: "http", host: "noscheme-port.example.com", port: "9443"},
		{scheme: "https", host: "noscheme-port.example.com", port: "9443"},
		{host: "noscheme-port.example.com", port: "9443", connect: true},
		{scheme: "http", host: "fd00::3", port: "80"},
		{scheme: "https", host: "fd00::3", port: "443"},
	}
	for _, tc := range allowed {
		if _, ok := policy.allows(tc); !ok {
			t.Errorf("target %+v should be allowed", tc)
		}
	}

	denied := []proxyRequestTarget{
		// No automatic 80/443 added for custom-port entries.
		{scheme: "http", host: "app.example.com", port: "80"},
		{scheme: "https", host: "app.example.com", port: "443"},
		{host: "app.example.com", port: "80", connect: true},
		{host: "app.example.com", port: "443", connect: true},
		{host: "sso.example.com", port: "443", connect: true},
		{host: "noscheme-port.example.com", port: "80", connect: true},
		{host: "noscheme-port.example.com", port: "443", connect: true},
		// Scheme enforced when explicitly configured in URL.
		{scheme: "https", host: "app.example.com", port: "8080"},
		{scheme: "http", host: "allowed.example.com", port: "443"},
		{scheme: "http", host: "allowed.example.com", port: "80"},
		{host: "allowed.example.com", port: "80", connect: true},
		{scheme: "http", host: "sso.example.com", port: "8443"},
		{scheme: "http", host: "noscheme.example.com", port: "443"},
		{scheme: "https", host: "noscheme.example.com", port: "80"},
		// Unlisted hosts or ports.
		{host: "app.example.com", port: "22", connect: true},
		{host: "evil.example.com", port: "443", connect: true},
		{host: "10.0.0.6", port: "3306", connect: true},
		{host: "app.example.com", port: ""},
	}
	for _, tc := range denied {
		if _, ok := policy.allows(tc); ok {
			t.Errorf("target %+v should be denied", tc)
		}
	}
}

func TestTargetPolicyWithoutAllowlist(t *testing.T) {
	script := webLoginConfig{Autofill: "script", Script: []webLoginStep{
		{Step: 1, Command: "open", Origin: "http://app.example.com:8080", Value: "https://sso.example.com:8443/login"},
	}}
	for _, allowedURLs := range [][]string{nil, {"", " "}} {
		policy := newTargetPolicy("http://app.example.com:8080", allowedURLs, script)
		for _, tc := range []proxyRequestTarget{
			{scheme: "http", host: "cdn.example.com", port: "80"},
			{scheme: "https", host: "cdn.example.com", port: "443"},
			{host: "cdn.example.com", port: "443", connect: true},
			{scheme: "http", host: "other.example.com", port: "8080"},
			{host: "other.example.com", port: "8443", connect: true},
		} {
			if _, ok := policy.allows(tc); !ok {
				t.Errorf("allowlist %q: Web port target %+v should be allowed", allowedURLs, tc)
			}
		}
		for _, tc := range []proxyRequestTarget{
			{host: "10.0.0.6", port: "3306", connect: true},
			{host: "10.0.0.6", port: "22", connect: true},
			{host: "10.0.0.6", port: "6379", connect: true},
			{scheme: "http", host: "other.example.com", port: "9090"},
		} {
			if _, ok := policy.allows(tc); ok {
				t.Errorf("allowlist %q: non-Web port target %+v should be denied", allowedURLs, tc)
			}
		}
	}
}

func TestParseProxyTarget(t *testing.T) {
	for _, tc := range []struct {
		method, uri string
		want        proxyRequestTarget
		ok          bool
	}{
		{http.MethodGet, "http://Example.com./a", proxyRequestTarget{scheme: "http", host: "example.com", port: "80"}, true},
		{http.MethodGet, "https://example.com:8443/a", proxyRequestTarget{scheme: "https", host: "example.com", port: "8443"}, true},
		{http.MethodGet, "http://[::ffff:10.0.0.5]:8080/a", proxyRequestTarget{scheme: "http", host: "10.0.0.5", port: "8080"}, true},
		{http.MethodGet, "ftp://example.com/a", proxyRequestTarget{}, false},
		{http.MethodGet, "http://example.com:0/a", proxyRequestTarget{}, false},
		{http.MethodGet, "http://example.com:080/a", proxyRequestTarget{}, false},
		{http.MethodConnect, "Example.com.:443", proxyRequestTarget{host: "example.com", port: "443", connect: true}, true},
		{http.MethodConnect, "[fd00:0::2]:8081", proxyRequestTarget{host: "fd00::2", port: "8081", connect: true}, true},
		{http.MethodConnect, "example.com", proxyRequestTarget{}, false},
		{http.MethodConnect, "example.com:https", proxyRequestTarget{}, false},
		{http.MethodConnect, "example.com:0", proxyRequestTarget{}, false},
		{http.MethodConnect, "example.com:65536", proxyRequestTarget{}, false},
	} {
		var r *http.Request
		if tc.method == http.MethodConnect {
			r = &http.Request{Method: http.MethodConnect, Host: tc.uri, URL: &url.URL{Host: tc.uri}}
		} else {
			r = httptest.NewRequest(tc.method, tc.uri, nil)
		}
		got, ok := parseProxyTarget(r)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("%s %s: got %+v %v, want %+v %v", tc.method, tc.uri, got, ok, tc.want, tc.ok)
		}
	}
}

func TestForbiddenTargetAddr(t *testing.T) {
	for _, value := range []string{
		"127.0.0.1", "::1", "::ffff:127.0.0.1", "0.0.0.0", "0.1.2.3", "::",
		"169.254.169.254", "fe80::1%eth0", "224.0.0.1", "255.255.255.255",
		"100.100.100.200", "168.63.129.16", "fd00:ec2::254", "fd20:ce::254",
		"64:ff9b::127.0.0.1", "64:ff9b::169.254.169.254", "64:ff9b::100.100.100.200",
	} {
		if !forbiddenTargetAddr(netip.MustParseAddr(value)) {
			t.Errorf("%s should be forbidden", value)
		}
	}
	for _, value := range []string{"10.0.0.5", "192.168.1.1", "172.16.0.1", "8.8.8.8", "fd00::1", "64:ff9b::8.8.8.8"} {
		if forbiddenTargetAddr(netip.MustParseAddr(value)) {
			t.Errorf("%s should be allowed", value)
		}
	}
}

func TestInternalTargetBlocker(t *testing.T) {
	blocker := newInternalTargetBlocker([]string{
		"http://core-svc.internal:8080",
		"http://10.99.0.10:8080",
		"redis-a.internal:6379,10.99.0.11:6379",
		"http://video-worker:9000",
		"10.99.0.12",
	})
	blocker.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "core-svc.internal":
			return []netip.Addr{netip.MustParseAddr("10.99.0.20")}, nil
		case "redis-a.internal":
			return []netip.Addr{netip.MustParseAddr("10.99.0.21")}, nil
		}
		return nil, nil
	}
	blocker.localInterfaces = func() []netip.Addr {
		return []netip.Addr{netip.MustParseAddr("10.99.0.30")}
	}

	for _, host := range []string{
		"core", "CORE.", "koko", "celery", "lion", "chen", "kael", "video-worker", "ansible-executor",
		"jms_core", "jms_web", "jms_redis",
		"core-svc.internal", "CORE-SVC.INTERNAL.", "redis-a.internal",
	} {
		if !blocker.blocksHost(host) {
			t.Errorf("host %q should be blocked as internal", host)
		}
	}
	for _, host := range []string{"app.example.com", "web", "jms_app.example.com"} {
		if blocker.blocksHost(host) {
			t.Errorf("host %q should not be blocked as internal", host)
		}
	}

	// Endpoints with a port block only that port; bare addresses and Koko's own
	// interface addresses block every port.
	for _, target := range []string{
		"10.99.0.10:8080", "10.99.0.11:6379", "10.99.0.12:80", "10.99.0.12:3306",
		"10.99.0.20:8080", "10.99.0.21:6379", "10.99.0.30:80", "10.99.0.30:2222", "[::ffff:10.99.0.20]:8080",
	} {
		if !blocker.blocksAddrPort(netip.MustParseAddrPort(target)) {
			t.Errorf("%s should be blocked as internal", target)
		}
	}
	for _, target := range []string{
		"10.99.0.10:80", "10.99.0.11:80", "10.99.0.20:443", "10.99.0.21:80", "10.99.0.99:8080", "192.168.1.50:80",
	} {
		if blocker.blocksAddrPort(netip.MustParseAddrPort(target)) {
			t.Errorf("%s should not be blocked as internal", target)
		}
	}
}

func TestInternalTargetBlockerKeepsAddrsWhenLookupFails(t *testing.T) {
	core := netip.MustParseAddrPort("10.99.0.20:8080")
	addrs, lookupErr := []netip.Addr{core.Addr()}, error(nil)
	blocker := newInternalTargetBlocker([]string{"http://core-svc.internal:8080"})
	blocker.localInterfaces = nil
	blocker.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return addrs, lookupErr
	}
	expire := func() {
		blocker.mu.Lock()
		blocker.resolvedAt = time.Time{}
		blocker.mu.Unlock()
	}

	if !blocker.blocksAddrPort(core) {
		t.Fatal("resolved Core address should be blocked")
	}
	addrs, lookupErr = nil, errors.New("dns timeout")
	expire()
	if !blocker.blocksAddrPort(core) {
		t.Fatal("a failed lookup must keep the last known Core address blocked")
	}
	moved := netip.MustParseAddrPort("10.99.0.21:8080")
	addrs, lookupErr = []netip.Addr{moved.Addr()}, nil
	expire()
	if blocker.blocksAddrPort(core) || !blocker.blocksAddrPort(moved) {
		t.Fatal("a successful lookup should replace the previous addresses")
	}
}

func TestParseInternalEndpoint(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		host string
		port uint16
	}{
		{"http://core:8080", "core", 8080},
		{"https://JMS.Example.com.", "jms.example.com", 443},
		{"http://video-worker", "video-worker", 80},
		{"redis://redis", "redis", 0},
		{"redis:6379", "redis", 6379},
		{"10.1.2.3:26379", "10.1.2.3", 26379},
		{"[fd00::5]:6379", "fd00::5", 6379},
		{"10.1.2.3", "10.1.2.3", 0},
		{"::ffff:10.1.2.3", "10.1.2.3", 0},
		{"[fd00::5]", "fd00::5", 0},
		{"redis", "redis", 0},
		{"redis:", "redis", 0},
		{":6379", "", 6379},
	} {
		host, port := parseInternalEndpoint(tc.raw)
		if host != tc.host || port != tc.port {
			t.Errorf("parseInternalEndpoint(%q) = %q, %d; want %q, %d", tc.raw, host, port, tc.host, tc.port)
		}
	}
}

type targetTestCore struct {
	assetURL    string
	allowedURLs []string
}

func (c targetTestCore) GetPublicSetting() (model.PublicSetting, error) {
	return model.PublicSetting{}, nil
}

func (c targetTestCore) GetConnectTokenInfo(id string, _ bool) (webConnectToken, error) {
	return webConnectToken{ConnectToken: model.ConnectToken{
		Id: id, Value: "token-value", Protocol: "http",
		User:    model.User{ID: "user-1"},
		Actions: model.Actions{{Value: model.ActionConnect}},
		Asset:   model.Asset{ID: "asset-1", Address: c.assetURL, SpecInfo: model.SpecInfo{AllowedURLs: c.allowedURLs}},
	}}, nil
}

func (c targetTestCore) CreateSession(session model.Session) (model.Session, error) {
	return session, nil
}

func (c targetTestCore) SessionDisconnect(string) (model.Session, error) {
	return model.Session{}, nil
}

func (c targetTestCore) UploadReplay(string, string, model.ReplayVersion) error { return nil }

func (c targetTestCore) GetTerminalConfig() (model.TerminalConfig, error) {
	return model.TerminalConfig{}, nil
}

func (c targetTestCore) FinishReplyWithSize(string, int64) (model.Session, error) {
	return model.Session{}, nil
}

func (c targetTestCore) SessionReplayFailed(string, model.ReplayError) (model.Session, error) {
	return model.Session{}, nil
}

func (c targetTestCore) RecordSessionLifecycleLog(string, model.LifecycleEvent, model.SessionLifecycleLog) error {
	return nil
}

// startTargetTestProxy creates a Web session through the real credential
// endpoint and returns a proxy URL carrying its Proxy-Authorization.
func startTargetTestProxy(t *testing.T, core targetTestCore, allowLoopback bool, internalTargets ...string) *url.URL {
	t.Helper()
	srv, err := NewServer("127.0.0.1", "0", "", "", core)
	if err != nil {
		t.Fatal(err)
	}
	if len(internalTargets) > 0 {
		srv.SetInternalTargets(internalTargets...)
	}
	if allowLoopback {
		// Test servers listen on loopback, which production always refuses.
		srv.forbiddenAddr = func(netip.Addr) bool { return false }
	}
	proxy := httptest.NewServer(srv)
	t.Cleanup(func() {
		srv.Stop()
		proxy.Close()
	})

	ticket := auth.ConnectTickets.Create(&model.User{ID: "user-1"}, map[string]string{"Cookie": "test"}, "token-1", "")
	body, _ := json.Marshal(map[string]string{"token_id": "token-1", "token_value": "token-value"})
	request, _ := http.NewRequest(http.MethodPost, proxy.URL+credentialPathPrefix, bytes.NewReader(body))
	request.Header.Set("X-Koko-Connect-Ticket", ticket.ID)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var created createCredentialSessionResponse
	if err = json.NewDecoder(response.Body).Decode(&created); err != nil || response.StatusCode != http.StatusCreated {
		t.Fatalf("create Web session: status %d, err %v", response.StatusCode, err)
	}
	proxyURL, _ := url.Parse(proxy.URL)
	proxyURL.User = url.UserPassword(created.SessionID, ticket.ID)
	return proxyURL
}

// proxyRequest writes one request line by hand, so it can send CONNECT and
// targets that net/http clients refuse, and returns the proxy's status code.
func proxyRequest(t *testing.T, proxyURL *url.URL, method, requestURI string) int {
	t.Helper()
	conn, err := net.Dial("tcp", proxyURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	password, _ := proxyURL.User.Password()
	credentials := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + password))
	if _, err = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: target.invalid\r\nProxy-Authorization: Basic %s\r\n\r\n",
		method, requestURI, credentials); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	return response.StatusCode
}

func newTargetTestSite(t *testing.T) (string, string) {
	site := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(site.Close)
	return site.URL, strings.TrimPrefix(site.URL, "http://")
}

func TestProxyEnforcesAllowlist(t *testing.T) {
	assetURL, assetHost := newTargetTestSite(t)
	allowedURL, allowedHost := newTargetTestSite(t)
	noSchemeURL, noSchemeHost := newTargetTestSite(t)
	otherURL, otherHost := newTargetTestSite(t)

	// Test sites listen on random ports, so the asset is on a non-default port.
	limited := startTargetTestProxy(t, targetTestCore{
		assetURL:    assetURL,
		allowedURLs: []string{allowedURL, noSchemeHost},
	}, true)
	open := startTargetTestProxy(t, targetTestCore{assetURL: assetURL}, true)
	for _, tc := range []struct {
		name           string
		proxyURL       *url.URL
		method, target string
		want           int
	}{
		{"asset", limited, http.MethodGet, assetURL + "/", http.StatusOK},
		{"asset CONNECT", limited, http.MethodConnect, assetHost, http.StatusOK},
		{"allowlisted site", limited, http.MethodGet, allowedURL + "/", http.StatusOK},
		{"allowlisted site wrong scheme", limited, http.MethodGet, "https://" + allowedHost + "/", http.StatusForbidden},
		{"allowlisted host without scheme", limited, http.MethodGet, noSchemeURL + "/", http.StatusOK},
		{"allowlisted host without scheme CONNECT", limited, http.MethodConnect, noSchemeHost, http.StatusOK},
		{"no auto 80 on custom-port allowlist", limited, http.MethodGet, "http://127.0.0.1/", http.StatusForbidden},
		{"no auto 443 on custom-port allowlist", limited, http.MethodConnect, "127.0.0.1:443", http.StatusForbidden},
		{"other site", limited, http.MethodGet, otherURL + "/", http.StatusForbidden},
		{"other CONNECT", limited, http.MethodConnect, otherHost, http.StatusForbidden},
		{"unsupported scheme", limited, http.MethodGet, "ftp://" + otherHost + "/", http.StatusBadRequest},
		{"CONNECT without port", limited, http.MethodConnect, "127.0.0.1", http.StatusBadRequest},
		{"CONNECT non-numeric port", limited, http.MethodConnect, "127.0.0.1:https", http.StatusBadRequest},
		// Without allowlist: asset's port is allowed, arbitrary non-Web port (otherHost) is denied.
		{"asset without allowlist", open, http.MethodGet, assetURL + "/", http.StatusOK},
		{"asset CONNECT without allowlist", open, http.MethodConnect, assetHost, http.StatusOK},
		{"other non-Web port without allowlist", open, http.MethodGet, otherURL + "/", http.StatusForbidden},
		{"other non-Web port CONNECT without allowlist", open, http.MethodConnect, otherHost, http.StatusForbidden},
		{"non-Web DB port without allowlist", open, http.MethodConnect, "10.0.0.6:3306", http.StatusForbidden},
	} {
		if got := proxyRequest(t, tc.proxyURL, tc.method, tc.target); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestProxyRefusesForbiddenAddresses(t *testing.T) {
	siteURL, siteHost := newTargetTestSite(t)
	_, port, _ := net.SplitHostPort(siteHost)
	proxyURL := startTargetTestProxy(t, targetTestCore{assetURL: "http://asset.example.test:" + port}, false)
	for _, target := range []string{siteURL + "/", "http://localhost:" + port + "/", "http://[::ffff:127.0.0.1]:" + port + "/"} {
		if got := proxyRequest(t, proxyURL, http.MethodGet, target); got != http.StatusForbidden {
			t.Errorf("GET %s: got %d", target, got)
		}
	}
	if got := proxyRequest(t, proxyURL, http.MethodConnect, siteHost); got != http.StatusForbidden {
		t.Errorf("CONNECT %s: got %d", siteHost, got)
	}
}

func TestProxyRefusesInternalTargets(t *testing.T) {
	siteURL, siteHost := newTargetTestSite(t)
	_, port, _ := net.SplitHostPort(siteHost)
	proxyURL := startTargetTestProxy(
		t,
		targetTestCore{assetURL: "http://asset.example.test:" + port},
		true,
		"http://core-custom.internal:8080",
		"http://"+siteHost,
	)
	for _, tc := range []struct {
		method, target string
	}{
		{http.MethodGet, siteURL + "/"},
		{http.MethodConnect, siteHost},
		{http.MethodGet, "http://core/"},
		{http.MethodGet, "http://jms_core/"},
		{http.MethodGet, "http://core-custom.internal/"},
		{http.MethodConnect, "core-custom.internal:443"},
	} {
		if got := proxyRequest(t, proxyURL, tc.method, tc.target); got != http.StatusForbidden {
			t.Errorf("%s %s: got %d, want 403", tc.method, tc.target, got)
		}
	}
}

func TestProxyAllowsWebAssetOnInternalComponentHost(t *testing.T) {
	siteURL, siteHost := newTargetTestSite(t)
	// An internal component (e.g. external Redis) on the same address as the
	// Web asset, but on another port. Allowlisting it does not unblock it.
	proxyURL := startTargetTestProxy(t, targetTestCore{assetURL: siteURL, allowedURLs: []string{"127.0.0.1:6379"}}, true, "127.0.0.1:6379")
	for _, tc := range []struct {
		method, target string
		want           int
	}{
		{http.MethodGet, siteURL + "/", http.StatusOK},
		{http.MethodConnect, siteHost, http.StatusOK},
		{http.MethodConnect, "127.0.0.1:6379", http.StatusForbidden},
	} {
		if got := proxyRequest(t, proxyURL, tc.method, tc.target); got != tc.want {
			t.Errorf("%s %s: got %d, want %d", tc.method, tc.target, got, tc.want)
		}
	}
}
