package webproxy

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/pires/go-proxyproto"
)

func webProxyPolicy(cidrs string) (proxyproto.ConnPolicyFunc, error) {
	if strings.TrimSpace(cidrs) == "" {
		return nil, nil
	}
	ranges := strings.Split(cidrs, ",")
	for i, item := range ranges {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil || prefix.Bits() == 0 || prefix.Addr().Is4In6() {
			return nil, fmt.Errorf("invalid TRUSTED_PROXY_CIDRS entry %q: expected a specific IPv4 or IPv6 CIDR", item)
		}
		ranges[i] = prefix.Masked().String()
	}
	return proxyproto.PolicyFromRanges(ranges, proxyproto.USE, proxyproto.REJECT)
}

func requireProxyV1TCP(h *proxyproto.Header) error {
	if h.Version != 1 || h.Command != proxyproto.PROXY ||
		(h.TransportProtocol != proxyproto.TCPv4 && h.TransportProtocol != proxyproto.TCPv6) {
		return errors.New("web proxy requires a PROXY v1 TCP4 or TCP6 header")
	}
	return nil
}
