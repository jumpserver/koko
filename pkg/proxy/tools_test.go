package proxy

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"testing"
)

func TestParseUrlHostAndPort(t *testing.T) {
	validCases := []struct {
		name     string
		addr     string
		wantHost string
		wantPort int
		wantDial string
	}{
		{
			name:     "ipv4 with port",
			addr:     "https://10.0.0.1:6443",
			wantHost: "10.0.0.1",
			wantPort: 6443,
			wantDial: "10.0.0.1:6443",
		},
		{
			name:     "domain default https port",
			addr:     "https://k8s.example.com/api",
			wantHost: "k8s.example.com",
			wantPort: 443,
			wantDial: "k8s.example.com:443",
		},
		{
			name:     "domain default http port",
			addr:     "http://k8s.example.com/api",
			wantHost: "k8s.example.com",
			wantPort: 80,
			wantDial: "k8s.example.com:80",
		},
		{
			name:     "ipv6 with explicit port",
			addr:     "https://[2001:db8::1]:6443/api",
			wantHost: "2001:db8::1",
			wantPort: 6443,
			wantDial: "[2001:db8::1]:6443",
		},
		{
			name:     "ipv6 default https port",
			addr:     "https://[2001::1]",
			wantHost: "2001::1",
			wantPort: 443,
			wantDial: "[2001::1]:443",
		},
		{
			name:     "ipv6 ending with double colon default http port",
			addr:     "http://[2001:db8::]",
			wantHost: "2001:db8::",
			wantPort: 80,
			wantDial: "[2001:db8::]:80",
		},
		{
			name:     "ipv6 loopback with port",
			addr:     "https://[::1]:8443",
			wantHost: "::1",
			wantPort: 8443,
			wantDial: "[::1]:8443",
		},
		{
			name:     "ipv6 zone id with port",
			addr:     "https://[fe80::1%25eth0]:6443",
			wantHost: "fe80::1%eth0",
			wantPort: 6443,
			wantDial: "[fe80::1%eth0]:6443",
		},
		{
			name:     "uppercase https default port with userinfo",
			addr:     "HTTPS://user:pass@[2001:db8::1]/api",
			wantHost: "2001:db8::1",
			wantPort: 443,
			wantDial: "[2001:db8::1]:443",
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			host, port, err := ParseUrlHostAndPort(tc.addr)
			if err != nil {
				t.Fatalf("ParseUrlHostAndPort(%q) unexpected error: %v", tc.addr, err)
			}
			if host != tc.wantHost || port != tc.wantPort {
				t.Fatalf("ParseUrlHostAndPort(%q) = (%q, %d), want (%q, %d)",
					tc.addr, host, port, tc.wantHost, tc.wantPort)
			}
			if gotDial := net.JoinHostPort(host, strconv.Itoa(port)); gotDial != tc.wantDial {
				t.Fatalf("net.JoinHostPort(%q, %d) = %q, want %q", host, port, gotDial, tc.wantDial)
			}
		})
	}
}

func TestParseUrlHostAndPortInvalid(t *testing.T) {
	invalidCases := []struct {
		name           string
		addr           string
		wantErrInvalid bool
	}{
		{name: "empty address", addr: ""},
		{name: "missing scheme host only", addr: "k8s.example.com"},
		{name: "missing scheme host and port", addr: "10.0.0.1:6443"},
		{name: "scheme-less double slash host", addr: "//10.0.0.1:6443"},
		{name: "missing host", addr: "https:///api"},
		{name: "unbracketed ipv6", addr: "https://2001:db8::1"},
		{name: "trailing colon ipv4", addr: "https://10.0.0.1:", wantErrInvalid: true},
		{name: "trailing colon ipv6", addr: "https://[2001:db8::1]:", wantErrInvalid: true},
		{name: "zero port", addr: "https://10.0.0.1:0", wantErrInvalid: true},
		{name: "port above 65535", addr: "https://10.0.0.1:70000", wantErrInvalid: true},
		{name: "port integer overflow", addr: "https://10.0.0.1:99999999999999999999999", wantErrInvalid: true},
		{name: "non-numeric port", addr: "https://10.0.0.1:abc"},
		{name: "malformed url", addr: "://bad"},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ParseUrlHostAndPort(tc.addr)
			if err == nil {
				t.Fatalf("ParseUrlHostAndPort(%q) expected error, got nil", tc.addr)
			}
			if tc.wantErrInvalid && !errors.Is(err, ErrInvalidPort) {
				t.Fatalf("ParseUrlHostAndPort(%q) err = %v, want ErrInvalidPort", tc.addr, err)
			}
		})
	}
}

func TestReplaceURLHostAndPort(t *testing.T) {
	cases := []struct {
		name   string
		origin string
		ip     string
		port   int
		want   string
	}{
		{
			name:   "preserves raw path query and fragment",
			origin: "https://cluster.local:6443/k8s%2Fprod?watch=1#top",
			ip:     "127.0.0.1",
			port:   12345,
			want:   "https://127.0.0.1:12345/k8s%2Fprod?watch=1#top",
		},
		{
			name:   "ipv4 default https port omits port",
			origin: "https://cluster.local:6443/api",
			ip:     "127.0.0.1",
			port:   443,
			want:   "https://127.0.0.1/api",
		},
		{
			name:   "ipv4 default http port omits port",
			origin: "http://cluster.local:8080/api",
			ip:     "127.0.0.1",
			port:   80,
			want:   "http://127.0.0.1/api",
		},
		{
			name:   "ipv6 default https port wraps brackets and keeps raw path",
			origin: "https://cluster.local:6443/k8s%2Fprod?watch=1",
			ip:     "2001:db8::1",
			port:   443,
			want:   "https://[2001:db8::1]/k8s%2Fprod?watch=1",
		},
		{
			name:   "ipv6 default http port wraps brackets",
			origin: "http://cluster.local:8080/api",
			ip:     "::1",
			port:   80,
			want:   "http://[::1]/api",
		},
		{
			name:   "ipv6 explicit port with bare address",
			origin: "https://cluster.local/api",
			ip:     "2001:db8::1",
			port:   6443,
			want:   "https://[2001:db8::1]:6443/api",
		},
		{
			name:   "ipv6 explicit port with bracketed address",
			origin: "https://cluster.local/api",
			ip:     "[2001:db8::1]",
			port:   6443,
			want:   "https://[2001:db8::1]:6443/api",
		},
		{
			name:   "non-http scheme keeps port 80",
			origin: "wss://cluster.local:8443/api",
			ip:     "127.0.0.1",
			port:   80,
			want:   "wss://127.0.0.1:80/api",
		},
		{
			name:   "uppercase https default port preserves userinfo and force query",
			origin: "HTTPS://user:pass@cluster.local:6443/api?",
			ip:     "2001:db8::1",
			port:   443,
			want:   "https://user:pass@[2001:db8::1]/api?",
		},
		{
			name:   "ipv6 zone id encodes cleanly on default port",
			origin: "https://cluster.local:6443/api",
			ip:     "fe80::1%eth0",
			port:   443,
			want:   "https://[fe80::1%25eth0]/api",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := url.Parse(tc.origin)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", tc.origin, err)
			}
			originalHost := parsed.Host
			got := ReplaceURLHostAndPort(parsed, tc.ip, tc.port)
			if got != tc.want {
				t.Fatalf("ReplaceURLHostAndPort(%q, %q, %d) = %q, want %q",
					tc.origin, tc.ip, tc.port, got, tc.want)
			}
			if parsed.Host != originalHost {
				t.Fatalf("originUrl was mutated: got host %q, want %q", parsed.Host, originalHost)
			}
			if _, err := url.Parse(got); err != nil {
				t.Fatalf("rewritten URL %q is invalid: %v", got, err)
			}
		})
	}

	if got := ReplaceURLHostAndPort(nil, "127.0.0.1", 443); got != "" {
		t.Fatalf("ReplaceURLHostAndPort(nil) = %q, want empty string", got)
	}
}
