package webproxy

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/pires/go-proxyproto"
)

func TestWebProxyClientAddress(t *testing.T) {
	binaryHeader := proxyproto.HeaderProxyFromAddrs(2, &net.TCPAddr{IP: net.IPv4(192, 0, 2, 11), Port: 41000}, &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5001})
	v2, err := binaryHeader.Format()
	if err != nil {
		t.Fatal(err)
	}
	const ipv4 = "PROXY TCP4 192.0.2.11 192.0.2.1 41000 5001\r\n"
	for _, tt := range []struct {
		name, cidrs, prefix, want string
	}{
		{"default direct", "", "", "127.0.0.1"},
		{"other peer direct", "192.0.2.1/32", "", "127.0.0.1"},
		{"trusted TCP4", "127.0.0.1/32", ipv4, "192.0.2.11"},
		{"trusted TCP6", "::1/128, 127.0.0.1/32", "PROXY TCP6 2001:db8::11 2001:db8::1 41000 5001\r\n", "2001:db8::11"},
		{"trusted requires header", "127.0.0.1/32", "", ""},
		{"trusted requires v1", "127.0.0.1/32", string(v2), ""},
		{"trusted requires address", "127.0.0.1/32", "PROXY UNKNOWN\r\n", ""},
		{"other peer cannot supply header", "192.0.2.1/32", ipv4, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, err := NewServer("127.0.0.1", "0", tt.cidrs, "", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			s.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, remoteHost(r.RemoteAddr))
			})
			l, err := net.Listen("tcp4", s.server.Addr)
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = s.serve(l) }()
			t.Cleanup(func() { _ = s.server.Close(); _ = l.Close() })

			c, err := net.DialTimeout("tcp4", l.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err = c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err = io.WriteString(c, tt.prefix+"GET / HTTP/1.1\r\nHost: localhost\r\nX-Forwarded-For: 192.0.2.99\r\nConnection: close\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			res, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				var timeout net.Error
				if tt.want != "" || (errors.As(err, &timeout) && timeout.Timeout()) {
					t.Fatal(err)
				}
				return
			}
			defer res.Body.Close()
			if tt.want == "" {
				if res.StatusCode < 400 {
					t.Fatalf("unexpected HTTP status %d", res.StatusCode)
				}
				return
			}
			body, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != http.StatusOK || string(body) != tt.want {
				t.Fatalf("HTTP status %d, address %q, error %v", res.StatusCode, body, err)
			}
		})
	}
}

func TestInvalidWebProxyTrustedCIDRs(t *testing.T) {
	for _, value := range []string{"127.0.0.1/32,bad", "0.0.0.0/0", "::/0", "::ffff:127.0.0.1/128"} {
		if _, err := NewServer("127.0.0.1", "0", value, "", "", nil); err == nil {
			t.Errorf("accepted invalid proxy configuration %q", value)
		}
	}
}
