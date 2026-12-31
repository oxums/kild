package bridge

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/lu2000luk/kild/plugins/egress/direct"
)

// The firewall is one nftables table of the inet family, owned by this
// component and named after its prefix, so it never touches rules it did not
// create. Every change re-renders the whole rule set and loads it with one
// `nft -f -`, which the kernel applies as a single transaction (the same
// approach as kube-proxy's nftables mode): there is never a moment with half
// the rules. Chains are flushed and refilled; the counter sets are created once
// and never flushed, so traffic totals survive rule changes.
//
// Bridged traffic between two workloads of one environment reaches the inet
// forward hook through br_netfilter (net.bridge.bridge-nf-call-iptables=1),
// which is what makes per-pair counters and per-workload limits work inside a
// bridge. Between bridges the traffic is routed, so isolation works either way.

// ruleNet is one environment network as the firewall sees it.
type ruleNet struct {
	Bridge    string
	GW4, GW6  string
	OldGWs    []netip.Addr // of ranges it had before, while workloads still use them (ranges.go)
	ReachFrom []string     // bridges allowed to open connections into this one
	Services  [][2]uint32  // node services: gateway TCP port → the listener's port (services.go)
}

// ruleAtt is one attached workload.
type ruleAtt struct {
	Bridge   string
	IP4, IP6 string
	GW4, GW6 string
	In, Out  uint64 // bytes per second into and out of the workload; 0 = unlimited
	Blocked  bool
	// Egress (D89, egress.go).
	Strict   bool     // allow-list: only Cidrs and addresses learned from DNS
	Cidrs    []string // allowed ranges, both families
	Mark     uint32   // l3 path: packets leaving are marked for its routing table
	Cut      uint8    // its rules changed while it ran: attState.cut
	Redirect uint16   // l7 path: TCP leaving is redirected to this port on the gateway
}

// ruleConnect is one network's kild connect tunnel (connect.go).
type ruleConnect struct {
	Dev    string // the WireGuard interface
	Bridge string // the network's bridge, the only place its peers may go
	Pool   string // the tunnel's subnet, "10.249.3.0/24"
	GW4    string // the network's IPv4 gateway, where its resolver listens
}

type ruleInput struct {
	Table       string
	BridgeGlob  string   // "kild-b*"
	CIDRs4      []string // every network's subnet, per family
	CIDRs6      []string
	Nets        []ruleNet
	Atts        []ruleAtt
	Egress      direct.Policy
	HostPorts   []uint16 // host TCP ports workloads may reach besides DNS
	SetSize     int      // elements per counter set
	BurstMillis int      // limit burst, as milliseconds of the rate
	Priority    int      // filter chains' priority (lower runs first)
	Connect     []ruleConnect
	Mesh        *ruleMesh // the network between nodes (mesh_nft.go); nil: none
}

type family struct {
	ip, addr, suffix string // "ip", "ipv4_addr", "4"
}

var families = []family{{"ip", "ipv4_addr", "4"}, {"ip6", "ipv6_addr", "6"}}

func (f family) of(a ruleAtt) (addr, gw string) {
	if f.suffix == "4" {
		return a.IP4, a.GW4
	}
	return a.IP6, a.GW6
}

func (f family) cidrs(in ruleInput) string {
	l := in.CIDRs4
	if f.suffix == "6" {
		l = in.CIDRs6
	}
	if len(l) == 0 {
		return ""
	}
	return "{ " + strings.Join(l, ", ") + " }"
}

// inside is every range of the environment networks: the ones here and those on other nodes.
func (f family) inside(in ruleInput) string {
	l := append(append([]string{}, in.CIDRs4...), in.CIDRs6...)
	if in.Mesh != nil {
		l = append(l, in.Mesh.CIDRs...)
	}
	return f.only(l)
}

// render returns the nft script that brings the table to the desired state.
func render(in ruleInput) string {
	var b strings.Builder
	t := "inet " + in.Table
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	glob := quote(in.BridgeGlob)
	reject := "reject with icmpx type admin-prohibited" // fails fast, unlike a silent drop

	w("add table %s", t)
	for _, f := range families {
		w("add set %s flows%s { type %s . %s; size %d; flags dynamic; }", t, f.suffix, f.addr, f.addr, in.SetSize)
		w("add set %s tx%s { type %s; size %d; flags dynamic; }", t, f.suffix, f.addr, in.SetSize)
		w("add set %s rx%s { type %s; size %d; flags dynamic; }", t, f.suffix, f.addr, in.SetSize)
		// Egress (D89): per-workload allow-lists (static ranges, and addresses
		// learned from DNS answers with a timeout, never flushed: forget) and counters
		// of what leaves the environment networks.
		w("add set %s egtx%s { type %s; size %d; flags dynamic; }", t, f.suffix, f.addr, in.SetSize)
		w("add set %s egrx%s { type %s; size %d; flags dynamic; }", t, f.suffix, f.addr, in.SetSize)
		w("add set %s egdns%s { type %s . %s; size %d; flags timeout; }", t, f.suffix, f.addr, f.addr, in.SetSize)
		w("add set %s egcidr%s { type %s . %s; flags interval; }", t, f.suffix, f.addr, f.addr)
		w("flush set %s egcidr%s", t, f.suffix)
		w("add set %s egstrict%s { type %s; }", t, f.suffix, f.addr)
		w("flush set %s egstrict%s", t, f.suffix)
		if el := egressElements(in.Atts, f); len(el.strict) > 0 {
			w("add element %s egstrict%s { %s }", t, f.suffix, strings.Join(el.strict, ", "))
			if len(el.cidrs) > 0 {
				w("add element %s egcidr%s { %s }", t, f.suffix, strings.Join(el.cidrs, ", "))
			}
		}
		for _, name := range []string{"deny", "allow"} {
			w("add set %s %s%s { type %s; flags interval; auto-merge; }", t, name, f.suffix, f.addr)
			w("flush set %s %s%s", t, name, f.suffix)
		}
		v6 := f.suffix == "6"
		if el := direct.Split(in.Egress.Deny, v6); len(el) > 0 {
			w("add element %s deny%s { %s }", t, f.suffix, strings.Join(el, ", "))
		}
		if el := direct.Split(in.Egress.Allow, v6); len(el) > 0 {
			w("add element %s allow%s { %s }", t, f.suffix, strings.Join(el, ", "))
		}
	}
	base := []struct{ name, spec string }{
		{"input", fmt.Sprintf("type filter hook input priority %d; policy accept;", in.Priority)},
		{"forward", fmt.Sprintf("type filter hook forward priority %d; policy accept;", in.Priority)},
		{"output", fmt.Sprintf("type filter hook output priority %d; policy accept;", in.Priority)},
		{"postrouting", "type nat hook postrouting priority 90; policy accept;"},
		{"eg_mark", "type filter hook prerouting priority -150; policy accept;"}, // l3 egress paths: mark before routing
		{"eg_pre", "type nat hook prerouting priority -100; policy accept;"},     // l7 egress paths: redirect to the proxy
	}
	chains := []string{"host_in", "wl_out", "wl_peer", "wl_in", "lim_out", "lim_in", "count", "cn_out", "cn_in", "eg_cut"}
	external := "" // matches packets that leave the environment networks
	if in.Mesh != nil {
		external = " oifname != " + quote(in.Mesh.Dev)
		chains = append(chains, meshChainIn, meshChainOut, meshChainHost)
		declareMesh(w, in.Mesh, t)
	}
	for _, c := range base {
		w("add chain %s %s { %s }", t, c.name, c.spec)
		w("flush chain %s %s", t, c.name)
	}
	for _, c := range chains {
		w("add chain %s %s", t, c)
		w("flush chain %s %s", t, c)
	}
	r := func(chain, rule string, a ...any) { w("add rule %s %s %s", t, chain, fmt.Sprintf(rule, a...)) }

	// Hooks: only packets entering or leaving one of our bridges, or coming
	// out of a kild connect tunnel, are looked at. A tunnel's own UDP arrives
	// on the physical interface and passes this table (policy accept); another
	// firewall on the host (ufw, firewalld) may still drop it, and then its
	// listen port has to be opened there.
	for _, c := range in.Connect { // before the generic rules: a peer is never routed anywhere but its own bridge
		r("input", "iifname %s jump cn_in", quote(c.Dev))
		r("forward", "iifname %s jump cn_out", quote(c.Dev))
	}
	hookMesh(r, in) // before the generic rules too: what comes from another node is checked first
	r("input", "iifname %s jump host_in", glob)
	r("forward", "iifname %s jump wl_out", glob)
	r("forward", "oifname %s jump wl_in", glob)
	for _, f := range families { // egress accounting: what leaves (and comes back to) the environment networks
		if p := f.cidrs(in); p != "" {
			r("forward", "iifname %s oifname != %s%s %s saddr %s add @egtx%s { %s saddr counter }", glob, glob, external, f.ip, p, f.suffix, f.ip)
			r("forward", "oifname %s iifname != %s%s %s daddr %s add @egrx%s { %s daddr counter }", glob, glob, strings.Replace(external, "oif", "iif", 1), f.ip, p, f.suffix, f.ip)
		}
	}
	r("forward", "jump count")
	r("output", "oifname %s jump lim_in", glob)
	r("output", "oifname %s jump count", glob)

	// Workload → host: DNS on the gateway, ICMP, replies and allow-listed ports; nothing else.
	r("host_in", "jump lim_out")
	r("host_in", "jump count")
	renderRedirectCut(r, in)
	r("host_in", "ct state established,related accept")
	for _, n := range in.Nets {
		if n.GW4 != "" {
			r("host_in", "iifname %s ip daddr %s meta l4proto { tcp, udp } th dport 53 accept", quote(n.Bridge), n.GW4)
			r("host_in", "iifname %s ip daddr %s icmp type echo-request accept", quote(n.Bridge), n.GW4)
		}
		if n.GW6 != "" {
			r("host_in", "iifname %s ip6 daddr %s meta l4proto { tcp, udp } th dport 53 accept", quote(n.Bridge), n.GW6)
		}
	}
	for _, n := range in.Nets {
		for _, gw := range n.OldGWs {
			f := families[0]
			if gw.Is6() {
				f = families[1]
			}
			r("host_in", "iifname %s %s daddr %s meta l4proto { tcp, udp } th dport 53 accept", quote(n.Bridge), f.ip, gw)
			if gw.Is4() {
				r("host_in", "iifname %s ip daddr %s icmp type echo-request accept", quote(n.Bridge), gw)
			}
		}
	}
	r("host_in", "meta l4proto ipv6-icmp accept") // neighbour discovery
	renderServices(r, in)                         // node services on the gateway (services.go)
	renderRedirectIn(r, in)                       // l7 egress paths: the proxy port on the gateway (egress.go)
	if len(in.HostPorts) > 0 {
		ports := make([]string, len(in.HostPorts))
		for i, p := range in.HostPorts {
			ports[i] = fmt.Sprint(p)
		}
		r("host_in", "tcp dport { %s } accept", strings.Join(ports, ", "))
	}
	r("host_in", "%s", reject)

	// Workload → anywhere routed.
	r("wl_out", "jump lim_out")
	r("wl_out", "oifname %s goto wl_peer", glob)
	if m := in.Mesh; m != nil {
		r("wl_out", "oifname %s goto %s", quote(m.Dev), meshChainOut)
		for _, f := range families { // a range on another node never leaves by the machine's own network
			if to := f.only(m.CIDRs); to != "" {
				r("wl_out", "%s daddr %s %s", f.ip, to, reject)
			}
		}
	}
	renderEgressCut(r, in, reject)
	r("wl_out", "ct state established,related return")
	renderEgressOut(r, in, reject) // allow-lists before the node's own allow and deny lists (egress.go)
	if !in.Egress.Enabled {
		r("wl_out", "%s", reject)
	} else {
		for _, f := range families {
			r("wl_out", "%s daddr @allow%s return", f.ip, f.suffix)
			r("wl_out", "%s daddr @deny%s %s", f.ip, f.suffix, reject)
		}
	}

	// Workload → workload: same environment, or a sibling that allows it (D14).
	for _, n := range in.Nets {
		r("wl_peer", "iifname %s oifname %s return", quote(n.Bridge), quote(n.Bridge))
		for _, from := range n.ReachFrom {
			r("wl_peer", "iifname %s oifname %s return", quote(from), quote(n.Bridge))
		}
	}
	r("wl_peer", "ct state established,related return")
	r("wl_peer", "%s", reject)

	// Anything routed → workload: peers were checked in wl_out; from outside only replies.
	r("wl_in", "jump lim_in")
	r("wl_in", "iifname %s return", glob)
	if in.Mesh != nil {
		r("wl_in", "iifname %s return", quote(in.Mesh.Dev)) // checked in ms_fwd
	}
	for _, c := range in.Connect {
		r("wl_in", "iifname %s oifname %s ip saddr %s return", quote(c.Dev), quote(c.Bridge), c.Pool)
	}
	r("wl_in", "ct state established,related return")
	r("wl_in", "%s", reject)

	// kild connect peers: their own environment's bridge and its resolver; not the node, its LAN or the internet.
	for _, c := range in.Connect {
		r("cn_out", "iifname %s oifname %s ip saddr %s return", quote(c.Dev), quote(c.Bridge), c.Pool)
		if to := in.Mesh.from(c.Bridge); to != "" { // its workloads on other nodes
			r("cn_out", "iifname %s oifname %s ip saddr %s ip daddr %s return", quote(c.Dev), quote(in.Mesh.Dev), c.Pool, to)
		}
	}
	r("cn_out", "ct state established,related return")
	r("cn_out", "%s", reject)
	r("cn_in", "ct state established,related accept")
	for _, c := range in.Connect {
		if c.GW4 != "" {
			r("cn_in", "iifname %s ip daddr %s meta l4proto { tcp, udp } th dport 53 accept", quote(c.Dev), c.GW4)
		}
	}
	r("cn_in", "icmp type echo-request accept")
	r("cn_in", "%s", reject)

	// Per-workload limits (D47). A blocked workload keeps DNS so its errors stay readable.
	burst := func(rate uint64) uint64 { return max(1500, rate*uint64(max(1, in.BurstMillis))/1000) }
	for _, a := range in.Atts {
		for _, f := range families {
			addr, gw := f.of(a)
			if addr == "" {
				continue
			}
			if a.Blocked {
				if gw != "" {
					r("lim_out", "%s saddr %s %s daddr %s meta l4proto { tcp, udp } th dport 53 return", f.ip, addr, f.ip, gw)
					r("lim_in", "%s daddr %s %s saddr %s meta l4proto { tcp, udp } th sport 53 return", f.ip, addr, f.ip, gw)
				}
				r("lim_out", "%s saddr %s drop", f.ip, addr)
				r("lim_in", "%s daddr %s drop", f.ip, addr)
				continue
			}
			if a.Out > 0 {
				r("lim_out", "%s saddr %s limit rate over %d bytes/second burst %d bytes drop", f.ip, addr, a.Out, burst(a.Out))
			}
			if a.In > 0 {
				r("lim_in", "%s daddr %s limit rate over %d bytes/second burst %d bytes drop", f.ip, addr, a.In, burst(a.In))
			}
		}
	}

	renderEgressPaths(r, in) // marks for l3 paths, redirects for l7 paths (egress.go)
	renderMesh(r, in, reject)

	// Counters: per workload each way, and per pair (D42's traffic wires).
	for _, f := range families {
		p := f.cidrs(in)
		if p == "" {
			continue
		}
		r("count", "%s saddr %s add @tx%s { %s saddr counter }", f.ip, p, f.suffix, f.ip)
		r("count", "%s daddr %s add @rx%s { %s daddr counter }", f.ip, p, f.suffix, f.ip)
		r("count", "%s saddr %s %s daddr %s add @flows%s { %s saddr . %s daddr counter }", f.ip, p, f.ip, p, f.suffix, f.ip, f.ip)
		if in.Egress.Enabled {
			r("postrouting", "%s saddr %s oifname != %s%s masquerade", f.ip, p, glob, external)
		}
	}
	return b.String()
}

func quote(s string) string { return `"` + s + `"` }
