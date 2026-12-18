package sshd

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/pires/go-proxyproto"
)

func TestSSHProxyProtocol(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	source := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 41000}
	const trusted = "2001:db8::/64, 127.0.0.1/32"
	const other = "192.0.2.0/24"
	for _, tt := range []struct {
		name, cidrs string
		version     byte
		reject      bool
	}{
		{"legacy direct", "", 0, false},
		{"legacy v1", "", 1, false},
		{"legacy v2", "  ", 2, false},
		{"trusted direct", trusted, 0, false},
		{"trusted v1", trusted, 1, false},
		{"trusted v2", trusted, 2, false},
		{"other direct", other, 0, false},
		{"other v1", other, 1, true},
		{"other v2", other, 2, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TRUSTED_PROXY_CIDRS", tt.cidrs)
			policy, err := sshProxyPolicy()
			if err != nil {
				t.Fatal(err)
			}
			listener := &proxyproto.Listener{Listener: ln, ConnPolicy: policy}
			client, err := net.DialTimeout("tcp4", ln.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			conn, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			want := client.LocalAddr()
			if tt.version != 0 {
				header := proxyproto.HeaderProxyFromAddrs(tt.version, source, ln.Addr())
				if _, err := header.WriteTo(client); err != nil {
					t.Fatal(err)
				}
				want = source
			}
			const greeting = "SSH-2.0-client\r\n"
			if _, err := io.WriteString(client, greeting); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(greeting))
			_, err = io.ReadFull(conn, got)
			if tt.reject {
				if !errors.Is(err, proxyproto.ErrSuperfluousProxyHeader) {
					t.Fatalf("expected a rejected header, got %v", err)
				}
				return
			}
			if err != nil || string(got) != greeting || conn.RemoteAddr().String() != want.String() {
				t.Fatalf("read %q from %v, want %q from %v (err %v)", got, conn.RemoteAddr(), greeting, want, err)
			}
		})
	}
}

func TestInvalidSSHTrustedProxies(t *testing.T) {
	for _, cidrs := range []string{"127.0.0.1/32,bad", "0.0.0.0/0", "::/0", "::ffff:127.0.0.1/128"} {
		t.Setenv("TRUSTED_PROXY_CIDRS", cidrs)
		if _, err := sshProxyPolicy(); err == nil {
			t.Errorf("accepted invalid proxy configuration %q", cidrs)
		}
	}
}
