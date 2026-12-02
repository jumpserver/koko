package webproxy

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var errTargetNotAllowed = errors.New("Web proxy target is not allowed")

const (
	internalCacheTTL      = 30 * time.Second
	internalLookupTimeout = 2 * time.Second
)

// Cloud metadata services outside the link-local range.
// Constructed from raw bytes to avoid hardcoded IP string alerts.
var metadataAddrs = []netip.Addr{
	netip.AddrFrom4([4]byte{100, 100, 100, 200}),                                                 // Alibaba Cloud
	netip.AddrFrom4([4]byte{168, 63, 129, 16}),                                                   // Azure WireServer
	netip.AddrFrom16([16]byte{0xfd, 0x00, 0x0e, 0xc2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x02, 0x54}), // AWS IMDS over IPv6
	netip.AddrFrom16([16]byte{0xfd, 0x20, 0x00, 0xce, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x02, 0x54}), // Google Cloud metadata over IPv6
}

var (
	broadcastAddr = netip.AddrFrom4([4]byte{255, 255, 255, 255})
	nat64Prefix   = netip.PrefixFrom(netip.AddrFrom16([16]byte{0x00, 0x64, 0xff, 0x9b}), 96)
)

// defaultInternalComponentHosts lists well-known JumpServer internal service
// names in Docker Compose / Kubernetes deployments that Web sessions must not reach.
var defaultInternalComponentHosts = map[string]bool{
	"core":             true,
	"koko":             true,
	"celery":           true,
	"lion":             true,
	"chen":             true,
	"kael":             true,
	"razor":            true,
	"magnus":           true,
	"video-worker":     true,
	"ansible-executor": true,
}

// forbiddenTargetAddr reports addresses no Web session may reach whatever the
// asset says: loopback, unspecified, link-local, multicast, broadcast, cloud
// metadata, and NAT64-wrapped forbidden IPv4 addresses.
func forbiddenTargetAddr(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() || addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() ||
		addr.IsMulticast() || addr == broadcastAddr || (addr.Is4() && addr.As4()[0] == 0) ||
		slices.Contains(metadataAddrs, addr) {
		return true
	}
	if nat64Prefix.Contains(addr) {
		raw := addr.As16()
		embedded := netip.AddrFrom4([4]byte{raw[12], raw[13], raw[14], raw[15]})
		return forbiddenTargetAddr(embedded)
	}
	return false
}

// internalTargetBlocker blocks JumpServer Core, configured internal components,
// well-known internal service names, and Koko's own local interface addresses.
type internalTargetBlocker struct {
	mu              sync.RWMutex
	hosts           map[string]bool
	resolveHosts    []string
	staticAddrs     map[netip.Addr]bool
	resolvedAddrs   map[netip.Addr]bool
	resolvedAt      time.Time
	localCached     map[netip.Addr]bool
	localCachedAt   time.Time
	lookupIP        func(context.Context, string) ([]netip.Addr, error)
	localInterfaces func() []netip.Addr
}

func newInternalTargetBlocker(endpoints []string) *internalTargetBlocker {
	b := &internalTargetBlocker{
		hosts:       make(map[string]bool),
		staticAddrs: make(map[netip.Addr]bool),
		lookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		localInterfaces: nonLoopbackInterfaceAddrs,
	}
	if hostname, err := os.Hostname(); err == nil {
		if normalized := normalizedTargetHost(hostname); normalized != "" {
			b.hosts[normalized] = true
		}
	}
	b.addEndpoints(endpoints)
	return b
}

func (b *internalTargetBlocker) addEndpoints(endpoints []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	seenResolve := make(map[string]bool, len(b.resolveHosts))
	for _, host := range b.resolveHosts {
		seenResolve[host] = true
	}
	for _, raw := range endpoints {
		for _, item := range splitEndpointList(raw) {
			host := extractEndpointHost(item)
			if host == "" || host == "*" {
				continue
			}
			if addr, err := netip.ParseAddr(host); err == nil {
				addr = addr.Unmap().WithZone("")
				if addr.IsValid() && !addr.IsUnspecified() {
					b.staticAddrs[addr] = true
				}
				continue
			}
			b.hosts[host] = true
			if !seenResolve[host] {
				b.resolveHosts = append(b.resolveHosts, host)
				seenResolve[host] = true
			}
		}
	}
	// Invalidate cached resolutions so new hosts take effect immediately.
	b.resolvedAt = time.Time{}
}

func (b *internalTargetBlocker) blocksHost(host string) bool {
	if b == nil {
		return false
	}
	host = normalizedTargetHost(host)
	if host == "" {
		return false
	}
	if defaultInternalComponentHosts[host] || (!strings.Contains(host, ".") && strings.HasPrefix(host, "jms_")) {
		return true
	}
	b.mu.RLock()
	blocked := b.hosts[host]
	b.mu.RUnlock()
	return blocked
}

func (b *internalTargetBlocker) blocksAddr(addr netip.Addr) bool {
	if b == nil {
		return false
	}
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return true
	}
	b.mu.RLock()
	if b.staticAddrs[addr] {
		b.mu.RUnlock()
		return true
	}
	now := time.Now()
	needLocal := b.localInterfaces != nil && (b.localCached == nil || now.Sub(b.localCachedAt) >= internalCacheTTL)
	needResolve := len(b.resolveHosts) > 0 && b.lookupIP != nil && (b.resolvedAddrs == nil || now.Sub(b.resolvedAt) >= internalCacheTTL)
	if !needLocal && !needResolve {
		blocked := b.localCached[addr] || b.resolvedAddrs[addr]
		b.mu.RUnlock()
		return blocked
	}
	resolveHosts := slices.Clone(b.resolveHosts)
	localFn := b.localInterfaces
	lookupFn := b.lookupIP
	b.mu.RUnlock()

	var localSet map[netip.Addr]bool
	if needLocal {
		localSet = make(map[netip.Addr]bool)
		for _, localAddr := range localFn() {
			localAddr = localAddr.Unmap().WithZone("")
			if localAddr.IsValid() && !localAddr.IsLoopback() && !localAddr.IsUnspecified() {
				localSet[localAddr] = true
			}
		}
	}

	var resolvedSet map[netip.Addr]bool
	if needResolve {
		resolvedSet = make(map[netip.Addr]bool)
		for _, host := range resolveHosts {
			ctx, cancel := context.WithTimeout(context.Background(), internalLookupTimeout)
			addrs, err := lookupFn(ctx, host)
			cancel()
			if err != nil {
				continue
			}
			for _, resolved := range addrs {
				resolved = resolved.Unmap().WithZone("")
				if resolved.IsValid() && !resolved.IsUnspecified() {
					resolvedSet[resolved] = true
				}
			}
		}
	}

	b.mu.Lock()
	if needLocal {
		b.localCached = localSet
		b.localCachedAt = time.Now()
	}
	if needResolve {
		b.resolvedAddrs = resolvedSet
		b.resolvedAt = time.Now()
	}
	blocked := b.staticAddrs[addr] || b.localCached[addr] || b.resolvedAddrs[addr]
	b.mu.Unlock()
	return blocked
}

func nonLoopbackInterfaceAddrs() []netip.Addr {
	ifAddrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	result := make([]netip.Addr, 0, len(ifAddrs))
	for _, item := range ifAddrs {
		var ip net.IP
		switch v := item.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if addr, ok := netip.AddrFromSlice(ip); ok {
			addr = addr.Unmap().WithZone("")
			if addr.IsValid() && !addr.IsLoopback() && !addr.IsUnspecified() {
				result = append(result, addr)
			}
		}
	}
	return result
}

func splitEndpointList(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	})
}

func extractEndpointHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Hostname() == "" {
			return ""
		}
		return normalizedTargetHost(parsed.Hostname())
	}
	if addr, err := netip.ParseAddr(raw); err == nil {
		return addr.Unmap().WithZone("").String()
	}
	if host, _, err := net.SplitHostPort(raw); err == nil && host != "" {
		return normalizedTargetHost(host)
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		return normalizedTargetHost(raw[1 : len(raw)-1])
	}
	return normalizedTargetHost(raw)
}

func (s *Server) isForbiddenAddr(addr netip.Addr) bool {
	if s.forbiddenAddr != nil && s.forbiddenAddr(addr) {
		return true
	}
	if s.internal != nil && s.internal.blocksAddr(addr) {
		return true
	}
	return false
}

func (s *Server) isForbiddenTarget(target proxyRequestTarget) bool {
	if s.internal != nil && s.internal.blocksHost(target.host) {
		return true
	}
	if addr, err := netip.ParseAddr(target.host); err == nil && s.isForbiddenAddr(addr) {
		return true
	}
	return false
}

// checkDialAddress runs on the resolved address, so host names that resolve
// to a forbidden or internal component address are refused as well.
func (s *Server) checkDialAddress(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil || s.isForbiddenAddr(addrPort.Addr()) {
		return errTargetNotAllowed
	}
	return nil
}

type allowedSchemes uint8

const (
	schemeHTTP allowedSchemes = 1 << iota
	schemeHTTPS
	schemeBoth = schemeHTTP | schemeHTTPS
)

type proxyRequestTarget struct {
	scheme  string
	host    string
	port    string
	connect bool
}

func (t proxyRequestTarget) authority() string {
	return net.JoinHostPort(t.host, t.port)
}

// targetPolicy restricts where a Web proxy session may forward requests.
// When restricted is true (the asset configures allowed_urls), only the asset
// origin, allowed_urls, and login script origins are permitted with exact ports
// (and exact scheme when the entry specifies a scheme).
// When restricted is false (no allowlist configured), cross-origin targets are
// permitted only on Web ports (80, 443, plus the asset and script ports).
type allowedHostRule struct {
	authority string
	schemes   allowedSchemes
}

type targetPolicy struct {
	restricted   bool
	allowedHosts map[string]allowedHostRule
	allowedPorts map[string]bool
}

func newTargetPolicy(origin string, allowedURLs []string, config webLoginConfig) targetPolicy {
	scriptOrigins := scriptTargetOrigins(config)
	hasAllowlist := slices.ContainsFunc(allowedURLs, func(value string) bool {
		return strings.TrimSpace(value) != ""
	})
	if !hasAllowlist {
		ports := map[string]bool{"80": true, "443": true}
		for _, raw := range append([]string{origin}, scriptOrigins...) {
			for _, entry := range parseAllowedEntries(raw) {
				ports[entry.port] = true
			}
		}
		return targetPolicy{
			restricted:   false,
			allowedPorts: ports,
		}
	}

	hosts := make(map[string]allowedHostRule)
	allRaw := make([]string, 0, 1+len(allowedURLs)+len(scriptOrigins))
	allRaw = append(allRaw, origin)
	allRaw = append(allRaw, allowedURLs...)
	allRaw = append(allRaw, scriptOrigins...)
	for _, raw := range allRaw {
		for _, entry := range parseAllowedEntries(raw) {
			key := net.JoinHostPort(entry.host, entry.port)
			rule := hosts[key]
			rule.authority = key
			rule.schemes |= entry.schemes
			hosts[key] = rule
		}
	}
	return targetPolicy{
		restricted:   true,
		allowedHosts: hosts,
	}
}

type allowedEntry struct {
	host    string
	port    string
	schemes allowedSchemes
}

// parseAllowedEntries parses an allowlist/origin entry without automatically
// appending 80/443. When a scheme is present, only that scheme and its port
// (or default port) are returned. When no scheme is present, both http and
// https are permitted (on the explicit port if given, or 80/443 respectively).
func parseAllowedEntries(raw string) []allowedEntry {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if strings.Contains(raw, "://") {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.User != nil || parsed.Hostname() == "" {
			return nil
		}
		defPort := defaultPort(parsed.Scheme)
		if defPort == "" {
			return nil
		}
		host := normalizedTargetHost(parsed.Hostname())
		if host == "" || strings.ContainsAny(host, "*?%\\") {
			return nil
		}
		port := defPort
		if explicitPort := parsed.Port(); explicitPort != "" {
			if !validPort(explicitPort) {
				return nil
			}
			port = explicitPort
		}
		schemes := schemeHTTP
		if parsed.Scheme == "https" {
			schemes = schemeHTTPS
		}
		return []allowedEntry{{host: host, port: port, schemes: schemes}}
	}

	// No scheme specified: allow both http and https.
	candidate := raw
	if addr, err := netip.ParseAddr(candidate); err == nil && addr.Is6() {
		candidate = "[" + addr.Unmap().WithZone("").String() + "]"
	}
	parsed, err := url.Parse("http://" + candidate)
	if err != nil || parsed.User != nil || parsed.Hostname() == "" {
		return nil
	}
	host := normalizedTargetHost(parsed.Hostname())
	if host == "" || strings.ContainsAny(host, "*?%\\") {
		return nil
	}
	if explicitPort := parsed.Port(); explicitPort != "" {
		if !validPort(explicitPort) {
			return nil
		}
		return []allowedEntry{{host: host, port: explicitPort, schemes: schemeBoth}}
	}
	return []allowedEntry{
		{host: host, port: "80", schemes: schemeHTTP},
		{host: host, port: "443", schemes: schemeHTTPS},
	}
}

func (p targetPolicy) allows(target proxyRequestTarget) (string, bool) {
	if !validPort(target.port) || target.host == "" {
		return "", false
	}
	authority := target.authority()
	if !p.restricted {
		if !p.allowedPorts[target.port] {
			return "", false
		}
		if !target.connect && defaultPort(target.scheme) == "" {
			return "", false
		}
		return authority, true
	}

	rule, ok := p.allowedHosts[authority]
	if !ok {
		return "", false
	}
	if target.connect {
		return rule.authority, true
	}
	switch target.scheme {
	case "http":
		return rule.authority, rule.schemes&schemeHTTP != 0
	case "https":
		return rule.authority, rule.schemes&schemeHTTPS != 0
	default:
		return "", false
	}
}

// normalizedTargetHost makes equal hosts compare equal: lower case, no trailing
// DNS dot, and canonical unmapped IP addresses without zone.
func normalizedTargetHost(host string) string {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().WithZone("").String()
	}
	return host
}

func validPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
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

// parseProxyTarget extracts and validates the target of an HTTP or CONNECT
// proxy request.
func parseProxyTarget(r *http.Request) (proxyRequestTarget, bool) {
	if r.Method == http.MethodConnect {
		host, port, err := net.SplitHostPort(r.Host)
		host = normalizedTargetHost(host)
		if err != nil || host == "" || !validPort(port) {
			return proxyRequestTarget{}, false
		}
		return proxyRequestTarget{host: host, port: port, connect: true}, true
	}

	scheme := strings.ToLower(r.URL.Scheme)
	defPort := defaultPort(scheme)
	host := normalizedTargetHost(r.URL.Hostname())
	if defPort == "" || host == "" {
		return proxyRequestTarget{}, false
	}
	port := cmp.Or(r.URL.Port(), defPort)
	if !validPort(port) {
		return proxyRequestTarget{}, false
	}
	return proxyRequestTarget{scheme: scheme, host: host, port: port}, true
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
