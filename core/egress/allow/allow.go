// Package allow parses and matches egress allow-list entries (D89). It is a
// leaf package so network components (net/bridge, net/fake) and the core
// agree on what an entry means.
//
// An entry is an address range ("203.0.113.0/24", "2001:db8::/32"), a single
// address ("198.51.100.7"), a name ("api.stripe.com") or a wildcard name
// ("*.github.com": any name below github.com, at any depth, not github.com
// itself, like Cilium's toFQDNs matchPattern and Kubernetes' FQDN policies).
// Names are matched as the workload resolves them through the network's
// resolver; the addresses it gets back are allowed for the answer's TTL.
package allow

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// Split sorts entries into address ranges and name patterns, normalised
// (lowercase names, masked prefixes). The error names the bad entry and how
// to write it.
func Split(entries []string) (cidrs, domains []string, err error) {
	for _, raw := range entries {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" {
			continue
		}
		if p, perr := netip.ParsePrefix(e); perr == nil {
			cidrs = append(cidrs, p.Masked().String())
			continue
		}
		if a, aerr := netip.ParseAddr(e); aerr == nil {
			cidrs = append(cidrs, netip.PrefixFrom(a, a.BitLen()).String())
			continue
		}
		if !ValidPattern(e) {
			return nil, nil, fmt.Errorf("%q is neither an address range (203.0.113.0/24), an address (198.51.100.7) nor a name (api.stripe.com, *.github.com)", raw)
		}
		domains = append(domains, strings.TrimSuffix(e, "."))
	}
	return cidrs, domains, nil
}

// ValidPattern reports whether p is a name or a "*." wildcard name.
func ValidPattern(p string) bool {
	p = strings.TrimSuffix(strings.TrimPrefix(p, "*."), ".")
	if p == "" || len(p) > 253 || !strings.Contains(p, ".") {
		return false
	}
	for _, l := range strings.Split(p, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, c := range l {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
				return false
			}
		}
	}
	return true
}

// IsAddress reports an address, also in the ways of writing one that programs take: 127.1, 0x7f000001.
func IsAddress(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	last := host[strings.LastIndexByte(host, '.')+1:]
	return strings.HasPrefix(last, "0x") || last != "" && strings.Trim(last, "0123456789") == ""
}

// ValidHost reports whether p is one exact name.
func ValidHost(p string) bool {
	return ValidPattern(p) && !strings.HasPrefix(p, "*") && !IsAddress(p)
}

// Match reports whether name (as asked in a DNS question) is allowed by any pattern.
func Match(patterns []string, name string) bool {
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	for _, p := range patterns {
		if rest, ok := strings.CutPrefix(p, "*."); ok {
			if strings.HasSuffix(name, "."+rest) {
				return true
			}
		} else if name == p {
			return true
		}
	}
	return false
}

var nat64 = netip.MustParsePrefix("64:ff9b::/96") // RFC 6052: how a host that has only IPv6 reaches IPv4

// Embedded is the IPv4 address that a stands for where names are answered for
// NAT64 or as IPv4 in IPv6; any other address is itself. What is said about
// private addresses has to be said about this one too.
func Embedded(a netip.Addr) netip.Addr {
	if b := a.As16(); a.Is6() && nat64.Contains(a) {
		return netip.AddrFrom4([4]byte(b[12:]))
	}
	return a.Unmap()
}

// Within reports whether entry allows nothing beyond what ceiling allows: an
// address or range inside one of its ranges, or a name (or "*." wildcard)
// covered by one of its name patterns.
func Within(ceiling []string, entry string) bool {
	cidrs, names, err := Split(ceiling)
	if err != nil {
		return false
	}
	ec, en, err := Split([]string{entry})
	if err != nil || len(ec)+len(en) != 1 {
		return false
	}
	if len(ec) == 1 {
		q := netip.MustParsePrefix(ec[0])
		for _, c := range cidrs {
			if p := netip.MustParsePrefix(c); p.Bits() <= q.Bits() && p.Contains(q.Addr()) {
				return true
			}
		}
		return false
	}
	if rest, ok := strings.CutPrefix(en[0], "*."); ok {
		// "*.rest" needs a wildcard at rest or above it: a plain name covers only itself.
		return slices.ContainsFunc(names, func(n string) bool {
			y, ok := strings.CutPrefix(n, "*.")
			return ok && (rest == y || strings.HasSuffix(rest, "."+y))
		})
	}
	return Match(names, en[0])
}
