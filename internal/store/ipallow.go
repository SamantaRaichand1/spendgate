package store

import (
	"fmt"
	"net/netip"
	"strings"
)

// NormalizeAllowedIPs validates allowlist entries (bare IPs or CIDR
// prefixes, IPv4 or IPv6) and returns them in canonical CIDR form:
// a bare address becomes a /32 (IPv4) or /128 (IPv6) prefix, and a
// prefix is masked to its network address. An empty result means
// "any source IP may use the key".
func NormalizeAllowedIPs(entries []string) ([]string, error) {
	var out []string
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if strings.Contains(e, "/") {
			p, err := netip.ParsePrefix(e)
			if err != nil {
				return nil, fmt.Errorf("invalid allowed IP %q: %w", e, err)
			}
			out = append(out, p.Masked().String())
			continue
		}
		addr, err := netip.ParseAddr(e)
		if err != nil {
			return nil, fmt.Errorf("invalid allowed IP %q: %w", e, err)
		}
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()).String())
	}
	return out, nil
}

// IPAllowed reports whether addr may use a key with the given
// (normalised) allowlist. An empty allowlist allows every address.
// Unparseable entries never match, so a corrupted row fails closed
// for that entry rather than opening the key up.
func IPAllowed(allowed []string, addr netip.Addr) bool {
	if len(allowed) == 0 {
		return true
	}
	addr = addr.Unmap()
	for _, e := range allowed {
		p, err := netip.ParsePrefix(e)
		if err != nil {
			continue
		}
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
