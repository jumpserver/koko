package webproxy

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/pires/go-proxyproto"
)

func webProxyPolicy(cidrs string) (proxyproto.ConnPolicyFunc, error) {
	if strings.TrimSpace(cidrs) == "" {
		return nil, nil
	}
	var networks []netip.Prefix
	for item := range strings.SplitSeq(cidrs, ",") {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil || prefix.Bits() == 0 || prefix.Addr().Is4In6() {
			return nil, fmt.Errorf("invalid WEB_PROXY_TRUSTED_PROXY_CIDRS entry %q: expected a specific IPv4 or IPv6 CIDR", item)
		}
		networks = append(networks, prefix)
	}
	return func(opts proxyproto.ConnPolicyOptions) (proxyproto.Policy, error) {
		if peer, ok := opts.Upstream.(*net.TCPAddr); ok {
			ip := peer.AddrPort().Addr().Unmap().WithZone("")
			for _, network := range networks {
				if network.Contains(ip) {
					return proxyproto.REQUIRE, nil
				}
			}
		}
		return proxyproto.SKIP, nil
	}, nil
}

func requireProxyV1TCP(h *proxyproto.Header) error {
	if h.Version != 1 || h.Command != proxyproto.PROXY ||
		(h.TransportProtocol != proxyproto.TCPv4 && h.TransportProtocol != proxyproto.TCPv6) {
		return errors.New("web proxy requires a PROXY v1 TCP4 or TCP6 header")
	}
	return nil
}
