package config

import (
	"net/netip"
	"strings"

	"github.com/trick77/ship/kit/env"
)

// allowFrom reads a comma-separated list of addresses and CIDR networks. Unset or blank → nil, no restriction; a
// list without one entry is a fault, else a stray comma would open the agent to everyone.
func allowFrom(r *env.Reader, name string) []netip.Prefix {
	raw := r.String(name, "")
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []netip.Prefix
	for part := range strings.SplitSeq(raw, ",") {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		if a, err := netip.ParseAddr(s); err == nil && a.Zone() == "" {
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(s)
		// Callers are compared unmapped: a network written as ::ffff:… would never match one.
		if err != nil || p.Addr().Is4In6() {
			r.Fail("%s: %q is not an address or a CIDR network", name, s)
			continue
		}
		out = append(out, p.Masked())
	}
	if len(out) == 0 {
		r.Fail("%s: names no address", name)
	}
	return out
}
