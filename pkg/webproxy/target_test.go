package webproxy

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver/koko/pkg/auth"
)

func TestTargetPolicy(t *testing.T) {
	script := webLoginConfig{Autofill: "script", Script: []webLoginStep{
		{Step: 1, Command: "open", Origin: "http://app.example.com:8080", Value: "https://sso.example.com:8443/login"},
	}}
	for _, allowedURLs := range [][]string{nil, {"", " "}} {
		if policy := newTargetPolicy("http://app.example.com:8080", allowedURLs, script); !policy.allows("10.0.0.6:3306") {
			t.Errorf("an asset without an allowlist %q should not be limited", allowedURLs)
		}
	}

	policy := newTargetPolicy("http://app.example.com:8080", []string{"https://allowed.example.com", "http://[fd00::2]:8081"}, script)
	for _, target := range []string{
		"app.example.com:8080", "APP.example.com:8080", "app.example.com:80", "app.example.com:443",
		"allowed.example.com:443", "sso.example.com:8443", "[fd00:0::2]:8081",
	} {
		if !policy.allows(target) {
			t.Errorf("%s should be allowed", target)
		}
	}
	for _, target := range []string{"app.example.com:22", "evil.example.com:443", "10.0.0.6:3306", "app.example.com", ""} {
		if policy.allows(target) {
			t.Errorf("%s should be denied", target)
		}
	}
}

func TestProxyTarget(t *testing.T) {
	for _, tc := range []struct {
		method, uri, want string
		ok                bool
	}{
		{http.MethodGet, "http://Example.com/a", "Example.com:80", true},
		{http.MethodGet, "https://example.com:8443/a", "example.com:8443", true},
		{http.MethodGet, "ftp://example.com/a", "", false},
		{http.MethodConnect, "example.com:443", "example.com:443", true},
		{http.MethodConnect, "example.com", "example.com", false},
	} {
		r := httptest.NewRequest(tc.method, tc.uri, nil)
		if tc.method == http.MethodConnect {
			r.Host = tc.uri
		}
		got, ok := proxyTarget(r)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("%s %s: got %q %v", tc.method, tc.uri, got, ok)
		}
	}
}

func TestForbiddenTargetAddr(t *testing.T) {
	for _, value := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1", "0.0.0.0", "169.254.169.254", "fe80::1%eth0", "100.100.100.200", "fd00:ec2::254"} {
		if !forbiddenTargetAddr(netip.MustParseAddr(value)) {
			t.Errorf("%s should be forbidden", value)
		}
	}
	for _, value := range []string{"10.0.0.5", "192.168.1.1", "172.16.0.1", "8.8.8.8", "fd00::1"} {
		if forbiddenTargetAddr(netip.MustParseAddr(value)) {
			t.Errorf("%s should be allowed", value)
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
func startTargetTestProxy(t *testing.T, core targetTestCore, allowLoopback bool) *url.URL {
	t.Helper()
	srv, err := NewServer("127.0.0.1", "0", "", "", core)
	if err != nil {
		t.Fatal(err)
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
	allowedURL, _ := newTargetTestSite(t)
	otherURL, otherHost := newTargetTestSite(t)

	// Test sites listen on random ports, so the asset is on a non-default port.
	limited := startTargetTestProxy(t, targetTestCore{assetURL: assetURL, allowedURLs: []string{allowedURL}}, true)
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
		{"other site", limited, http.MethodGet, otherURL + "/", http.StatusForbidden},
		{"other CONNECT", limited, http.MethodConnect, otherHost, http.StatusForbidden},
		{"unsupported scheme", limited, http.MethodGet, "ftp://" + otherHost + "/", http.StatusBadRequest},
		{"CONNECT without port", limited, http.MethodConnect, "127.0.0.1", http.StatusBadRequest},
		{"other site without allowlist", open, http.MethodGet, otherURL + "/", http.StatusOK},
		{"other CONNECT without allowlist", open, http.MethodConnect, otherHost, http.StatusOK},
	} {
		if got := proxyRequest(t, tc.proxyURL, tc.method, tc.target); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestProxyRefusesForbiddenAddresses(t *testing.T) {
	siteURL, siteHost := newTargetTestSite(t)
	_, port, _ := net.SplitHostPort(siteHost)
	// Without an allowlist the session policy allows everything, so these 403s
	// come from the dial-time check.
	proxyURL := startTargetTestProxy(t, targetTestCore{assetURL: "http://asset.example.test"}, false)
	for _, target := range []string{siteURL + "/", "http://localhost:" + port + "/", "http://[::ffff:127.0.0.1]:" + port + "/"} {
		if got := proxyRequest(t, proxyURL, http.MethodGet, target); got != http.StatusForbidden {
			t.Errorf("GET %s: got %d", target, got)
		}
	}
	if got := proxyRequest(t, proxyURL, http.MethodConnect, siteHost); got != http.StatusForbidden {
		t.Errorf("CONNECT %s: got %d", siteHost, got)
	}
}
