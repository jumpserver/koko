package webproxy

import (
	"cmp"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
)

var errTargetNotAllowed = errors.New("Web proxy target is not allowed")

// Cloud metadata services outside the link-local range.
var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("100.100.100.200"), // Alibaba Cloud
	netip.MustParseAddr("168.63.129.16"),   // Azure WireServer
	netip.MustParseAddr("fd00:ec2::254"),   // AWS IMDS over IPv6
	netip.MustParseAddr("fd20:ce::254"),    // Google Cloud metadata over IPv6
}

// forbiddenTargetAddr reports addresses no Web session may reach whatever the
// asset says: Koko's own loopback services, link-local and cloud metadata.
func forbiddenTargetAddr(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	return !addr.IsValid() || addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() ||
		addr.IsMulticast() || (addr.Is4() && addr.As4()[0] == 0) || slices.Contains(metadataAddrs, addr)
}

// checkDialAddress runs on the resolved address, so host names that resolve
// to a forbidden address are refused as well.
func (s *Server) checkDialAddress(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil || s.forbiddenAddr(addrPort.Addr()) {
		return errTargetNotAllowed
	}
	return nil
}

// targetPolicy holds the host:port targets a Web session may reach.
// A nil policy allows every target.
type targetPolicy map[string]bool

// newTargetPolicy follows WebLite: an asset without an access allowlist is not
// limited. Otherwise the session may reach the asset origin, the allowlist and
// the login script origins, each on its port plus 80 and 443.
func newTargetPolicy(origin string, allowedURLs []string, config webLoginConfig) targetPolicy {
	if !slices.ContainsFunc(allowedURLs, func(value string) bool { return strings.TrimSpace(value) != "" }) {
		return nil
	}
	policy := targetPolicy{}
	for _, raw := range append(append([]string{origin}, allowedURLs...), scriptTargetOrigins(config)...) {
		parsed, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || parsed.Hostname() == "" || defaultPort(parsed.Scheme) == "" {
			continue
		}
		host := normalizedTargetHost(parsed.Hostname())
		for _, port := range []string{cmp.Or(parsed.Port(), defaultPort(parsed.Scheme)), "80", "443"} {
			policy[net.JoinHostPort(host, port)] = true
		}
	}
	return policy
}

func (p targetPolicy) allows(target string) bool {
	if p == nil {
		return true
	}
	host, port, err := net.SplitHostPort(target)
	return err == nil && p[net.JoinHostPort(normalizedTargetHost(host), port)]
}

// normalizedTargetHost makes equal hosts compare equal: lower case and
// canonical IP addresses.
func normalizedTargetHost(host string) string {
	host = strings.ToLower(host)
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return host
}

func defaultPort(scheme string) string {
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

// proxyTarget returns the host:port a proxy request asks for, or false when
// the request does not name a usable HTTP(S) or CONNECT target.
func proxyTarget(r *http.Request) (string, bool) {
	authority := r.Host
	if r.Method != http.MethodConnect {
		port := defaultPort(r.URL.Scheme)
		if port == "" || r.URL.Hostname() == "" {
			return "", false
		}
		authority = net.JoinHostPort(r.URL.Hostname(), cmp.Or(r.URL.Port(), port))
	}
	host, port, err := net.SplitHostPort(authority)
	return authority, err == nil && host != "" && port != ""
}

// scriptTargetOrigins returns the origins a validated login script works on,
// including the pages its open steps navigate to.
func scriptTargetOrigins(config webLoginConfig) []string {
	if config.Autofill != "script" {
		return nil
	}
	var origins []string
	for _, step := range config.Script {
		origins = append(origins, step.Origin)
		if step.Command != "open" {
			continue
		}
		base, err := url.Parse(step.Origin)
		if err != nil {
			continue
		}
		if target, err := url.Parse(cmp.Or(step.Value, step.Target)); err == nil {
			origins = append(origins, base.ResolveReference(target).String())
		}
	}
	return origins
}
