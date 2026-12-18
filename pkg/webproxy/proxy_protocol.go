package webproxy

import (
	"errors"

	"github.com/pires/go-proxyproto"
)

func requireProxyV1TCP(h *proxyproto.Header) error {
	if h.Version != 1 || h.Command != proxyproto.PROXY ||
		(h.TransportProtocol != proxyproto.TCPv4 && h.TransportProtocol != proxyproto.TCPv6) {
		return errors.New("web proxy requires a PROXY v1 TCP4 or TCP6 header")
	}
	return nil
}
