// Package proxytrust validates the PROXY protocol peers shared by KoKo listeners.
package proxytrust

import (
	"fmt"
	"net/netip"
	"os"
	"strings"

	"github.com/pires/go-proxyproto"
)

// FromEnv keeps the listener's existing default when no ranges are configured.
// A configured range restricts who may send a header, not who may connect directly.
func FromEnv(ifUnset proxyproto.ConnPolicyFunc) (proxyproto.ConnPolicyFunc, error) {
	cidrs := strings.TrimSpace(os.Getenv("TRUSTED_PROXY_CIDRS"))
	if cidrs == "" {
		return ifUnset, nil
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
