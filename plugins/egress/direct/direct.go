// Package direct is e/direct: egress by masquerading through the host, under
// the core egress policy (docs/06-networking.md, "Egress"). Workloads may reach
// the internet; they may not reach cloud metadata services, private and
// special-purpose ranges, link-local addresses or the host's own networks,
// unless an address range is allow-listed.
//
// There is no egress contract yet (it arrives with e/gateway and e/ts in P3),
// so P1's e/direct is a library: net/bridge asks it for the policy and renders
// it into its own nftables table. When the contract lands this package becomes
// the component behind it and the policy moves to the core's table.
package direct

import (
	"fmt"
	"net/netip"
	"strings"
)

// ID is the component id this policy will carry once egress has a contract.
const ID = "e/direct"

// DefaultDeny4 and DefaultDeny6 are what a workload may never reach through
// egress. Sources: RFC 1918 (private), RFC 6598 (shared/CGNAT, also Tailscale's
// 100.64.0.0/10 and Alibaba's metadata at 100.100.100.200), RFC 3927 link-local
// (AWS, GCP, Azure, DigitalOcean and OpenStack metadata at 169.254.169.254),
// RFC 6890 special-purpose registries, RFC 4193 unique-local and RFC 4291
// link-local for IPv6, and AWS's IPv6 metadata address fd00:ec2::254 (inside
// fc00::/7, listed for clarity). 168.63.129.16 looks public: Azure's host
// service, which gives a machine its secrets. The machine itself still asks it
// for names, and egress.allow opens it.
var (
	DefaultDeny4 = []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "168.63.129.16/32",
	}
	DefaultDeny6 = []string{
		"::/128", "::1/128", "::ffff:0:0/96", "64:ff9b:1::/48", "100::/64", "2001:db8::/32",
		"fc00::/7", "fe80::/10", "ff00::/8", "fd00:ec2::254/128",
	}
)

// Policy is the egress policy for every workload network on the node.
type Policy struct {
	Enabled bool           // false: workloads have no egress at all
	Deny    []netip.Prefix // destinations refused
	Allow   []netip.Prefix // exceptions to Deny (an allow-list by address range)
}

// NewPolicy builds the policy from the defaults, the host's own prefixes
// (always denied: the host's LAN) and the admin's extra deny and allow lists.
func NewPolicy(enabled bool, hostPrefixes []netip.Prefix, extraDeny, allow []string) (Policy, error) {
	p := Policy{Enabled: enabled}
	add := func(dst *[]netip.Prefix, list []string, what string) error {
		for _, s := range list {
			pfx, err := netip.ParsePrefix(strings.TrimSpace(s))
			if err != nil {
				return fmt.Errorf("%s: %q is not an address range like 10.0.0.0/8 or fd00::/8", what, s)
			}
			*dst = append(*dst, pfx.Masked())
		}
		return nil
	}
	if err := add(&p.Deny, DefaultDeny4, "built-in deny list"); err != nil {
		return p, err
	}
	if err := add(&p.Deny, DefaultDeny6, "built-in deny list"); err != nil {
		return p, err
	}
	for _, h := range hostPrefixes {
		p.Deny = append(p.Deny, h.Masked())
	}
	if err := add(&p.Deny, extraDeny, "egress.deny"); err != nil {
		return p, err
	}
	if err := add(&p.Allow, allow, "egress.allow"); err != nil {
		return p, err
	}
	return p, nil
}

// Split returns the policy's prefixes of one family as nft set elements.
func Split(list []netip.Prefix, v6 bool) []string {
	var out []string
	for _, p := range list {
		if p.Addr().Is6() == v6 { // ::ffff:0:0/96 is an IPv6 range to nft
			out = append(out, p.String())
		}
	}
	return out
}
