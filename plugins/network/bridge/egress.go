package bridge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/net/dns/dnsmessage"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/egress/allow"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// Egress (D89, docs/06-networking.md "Egress"): the core decides the policy,
// this component enforces it next to the workloads.
//
//   - Allow-lists: a workload in allow-list mode may only open connections
//     to its ranges (a static interval set keyed "workload . destination")
//     and to the addresses its allowed names resolved to through this
//     network's resolver, which adds them to a timeout set before the answer
//     reaches the workload (Cilium's DNS-based toFQDNs policy works the same
//     way). The node's deny list still applies after it.
//   - l3 paths (e/gateway): a WireGuard device per path with its own routing
//     table; the workload's packets are marked in prerouting and an ip rule
//     sends the mark to that table, so only that project's traffic takes the
//     tunnel. Masquerade on the device makes the gateway's address the source.
//   - l7 paths (e/ts): TCP leaving is DNATed to the egress component's
//     transparent proxy on the gateway address; other UDP than DNS is refused.
//   - Accounting: per-address counters of what crosses from a bridge to any
//     other interface (Attachment.egress_tx_bytes / egress_rx_bytes).

// pathSpec is one l3 path on the host.
type pathSpec struct {
	Dev         string
	Table, Mark uint32
	Priority    int
	WG          *networkv1.WireGuardPath
}

// learned is one address a workload may reach until Timeout passes.
type learned struct {
	Name           string // that was asked for
	Workload, Addr netip.Addr
	Timeout        time.Duration
}

func (n *network) pathDev(i int) string { return n.prefix + "g" + strconv.FormatInt(int64(i), 36) }

func (n *network) pathSpec(i int, wg *networkv1.WireGuardPath) pathSpec {
	c := n.cfg.Get()
	return pathSpec{Dev: n.pathDev(i), Table: uint32(c.EgressTableBase + i), Mark: uint32(c.EgressMarkBase + i), Priority: c.EgressRulePrio, WG: wg}
}

// checkEgressPolicy validates a policy before anything is changed.
func checkEgressPolicy(p *networkv1.EgressPolicy) error {
	if p == nil {
		return nil
	}
	for i, c := range p.AllowCidrs {
		if _, err := netip.ParsePrefix(c); err != nil {
			return fmt.Errorf("/egress/allowCidrs/%d: %q is not an address range like 203.0.113.0/24", i, c)
		}
	}
	for i, d := range p.AllowDomains {
		if !allow.ValidPattern(d) {
			return fmt.Errorf("/egress/allowDomains/%d: %q is not a name like api.stripe.com or *.github.com", i, d)
		}
	}
	for i, d := range p.GrantDomains {
		if !allow.ValidHost(d) {
			return fmt.Errorf("/egress/grantDomains/%d: %q is not one exact name like repo.example.com", i, d)
		}
	}
	path := p.GetPath()
	if path == nil {
		return nil
	}
	wg := path.GetWireguard()
	switch {
	case path.Id == "":
		return errors.New("/egress/path/id: an egress path needs a stable id")
	case wg == nil && path.RedirectTcpPort == 0:
		return errors.New("/egress/path: set wireguard (an l3 path) or redirectTcpPort (an l7 path)")
	case wg != nil && path.RedirectTcpPort != 0:
		return errors.New("/egress/path: wireguard and redirectTcpPort are exclusive")
	case path.RedirectTcpPort > 65535:
		return errors.New("/egress/path/redirectTcpPort: a port is 1-65535")
	case wg != nil && (wg.PrivateKey == "" || wg.PeerPublicKey == "" || wg.Endpoint == ""):
		return errors.New("/egress/path/wireguard: privateKey, peerPublicKey and endpoint are required")
	case wg != nil:
		if _, err := netip.ParsePrefix(wg.Address); err != nil {
			return fmt.Errorf("/egress/path/wireguard/address: %q is not an address with its prefix like 10.73.0.2/32", wg.Address)
		}
	}
	return nil
}

// egressRule fills a rule attachment's egress fields. Callers hold n.mu.
func (n *network) egressRule(ra *ruleAtt, p *networkv1.EgressPolicy) {
	if p == nil {
		return
	}
	ra.Strict, ra.Cidrs = p.Allowlist, p.AllowCidrs
	if path := p.GetPath(); path != nil {
		if i, ok := n.paths[path.Id]; ok && path.GetWireguard() != nil {
			ra.Mark = n.pathSpec(i, nil).Mark
		}
		ra.Redirect = uint16(path.RedirectTcpPort)
	}
}

type egressEls struct{ strict, cidrs []string }

// egressElements lists one family's strict workloads and their allowed ranges.
func egressElements(atts []ruleAtt, f family) egressEls {
	var out egressEls
	for _, a := range atts {
		addr, _ := f.of(a)
		if !a.Strict || addr == "" {
			continue
		}
		out.strict = append(out.strict, addr)
		for _, c := range a.Cidrs {
			p, err := netip.ParsePrefix(c)
			if err != nil || p.Addr().Is4() != (f.suffix == "4") {
				continue
			}
			out.cidrs = append(out.cidrs, addr+" . "+p.Masked().String())
		}
	}
	return out
}

// renderEgressCut ends connections that a workload opened before its rules were
// what they are now, where they do not allow them: conntrack would let them go on
// for as long as they live. The last eight bits of a connection's mark say under
// which rules it was last looked at, so an allowed one is looked at once and then
// lives on, also when the address its name had is forgotten. Only what the
// workload opened itself counts: its answers to a kild connect tunnel are no egress.
//
// On an l7 path everything new goes to the proxy (host_in), so what still leaves
// here by itself is from before the path. What an earlier path or list sent to
// the proxy is ended in renderRedirectCut.
func renderEgressCut(r func(string, string, ...any), in ruleInput, reject string) {
	some := false
	for _, a := range in.Atts {
		if a.Cut == 0 {
			continue
		}
		for _, f := range families {
			if addr, _ := f.of(a); addr != "" {
				some = true
				old := fmt.Sprintf("%s saddr %s ct direction original ct mark and 0xff != %d", f.ip, addr, a.Cut)
				if a.Redirect != 0 {
					r("wl_out", "%s ct state established,related meta l4proto tcp reject with tcp reset", old)
					r("wl_out", "%s ct state established,related %s", old, reject)
				} else {
					r("wl_out", "%s ct state established,related jump eg_cut", old)
				}
				r("wl_out", "%s ct mark set ct mark and 0xffffff00 or %d", old, a.Cut)
			}
		}
	}
	if !some {
		return
	}
	no := func(what string) {
		r("eg_cut", "%smeta l4proto tcp reject with tcp reset", what) // the program sees it at once and connects again
		r("eg_cut", "%s%s", what, reject)
	}
	if !in.Egress.Enabled {
		no("")
		return
	}
	for _, f := range families {
		no(fmt.Sprintf("%s saddr @egstrict%s %s saddr . %s daddr != @egcidr%s %s saddr . %s daddr != @egdns%s ", f.ip, f.suffix, f.ip, f.ip, f.suffix, f.ip, f.ip, f.suffix))
		no(fmt.Sprintf("%s daddr != @allow%s %s daddr @deny%s ", f.ip, f.suffix, f.ip, f.suffix))
	}
}

// renderRedirectCut ends the connections the proxy of an l7 path carries for a
// workload from before its rules were what they are now. All of them: the proxy's
// side of a connection does not say whether a name on the list still covers it.
func renderRedirectCut(r func(string, string, ...any), in ruleInput) {
	for _, a := range in.Atts {
		if a.Cut == 0 {
			continue
		}
		for _, f := range families {
			addr, _ := f.of(a)
			p := f.inside(in)
			if addr == "" || p == "" {
				continue
			}
			// Redirected (dnat) from an address outside: not a node service on the gateway.
			via := fmt.Sprintf("iifname %s %s saddr %s ct direction original ct status dnat ct original %s daddr != %s ct mark and 0xff != %d",
				quote(a.Bridge), f.ip, addr, f.ip, p, a.Cut)
			r("host_in", "%s ct state established,related meta l4proto tcp reject with tcp reset", via)
			r("host_in", "%s ct mark set ct mark and 0xffffff00 or %d", via, a.Cut)
		}
	}
}

// narrows says whether a policy takes something away that the one before it
// allowed, or sends it another way. What only adds ends no open connection.
func narrows(was, now *networkv1.EgressPolicy) bool {
	if a, b := was.GetPath(), now.GetPath(); a.GetId() != b.GetId() || a.GetRedirectTcpPort() != b.GetRedirectTcpPort() {
		return true
	}
	if !now.GetAllowlist() {
		return false
	}
	return !was.GetAllowlist() || lost(was.AllowCidrs, now.AllowCidrs) || lost(was.AllowDomains, now.AllowDomains) || lost(was.GrantDomains, now.GrantDomains)
}

// lost says whether was has an entry that now does not have.
func lost(was, now []string) bool {
	return slices.ContainsFunc(was, func(x string) bool { return !slices.Contains(now, x) })
}

// renderEgressOut refuses what an allow-list does not cover, and UDP (but
// DNS) from workloads on an l7 path.
func renderEgressOut(r func(string, string, ...any), in ruleInput, reject string) {
	for _, f := range families {
		if len(egressElements(in.Atts, f).strict) > 0 {
			r("wl_out", "%s saddr @egstrict%s %s saddr . %s daddr != @egcidr%s %s saddr . %s daddr != @egdns%s %s",
				f.ip, f.suffix, f.ip, f.ip, f.suffix, f.ip, f.ip, f.suffix, reject)
		}
	}
	for _, a := range in.Atts {
		if a.Redirect == 0 {
			continue
		}
		for _, f := range families {
			if addr, _ := f.of(a); addr != "" {
				r("wl_out", "%s saddr %s meta l4proto udp %s", f.ip, addr, reject)
			}
		}
	}
}

// renderRedirectIn lets workloads on an l7 path reach the proxy port on their gateway.
func renderRedirectIn(r func(string, string, ...any), in ruleInput) {
	for _, a := range in.Atts {
		if a.Redirect == 0 {
			continue
		}
		for _, f := range families {
			addr, gw := f.of(a)
			if addr == "" || gw == "" {
				continue
			}
			r("host_in", "iifname %s %s saddr %s %s daddr %s tcp dport %d add @egtx%s { %s saddr counter } accept",
				quote(a.Bridge), f.ip, addr, f.ip, gw, a.Redirect, f.suffix, f.ip)
		}
	}
}

// renderEgressPaths marks packets of workloads on l3 paths and redirects
// TCP of workloads on l7 paths. Traffic to the environment networks
// themselves (peers, the gateway's DNS) is never touched.
func renderEgressPaths(r func(string, string, ...any), in ruleInput) {
	for _, a := range in.Atts {
		if a.Mark == 0 && a.Redirect == 0 {
			continue
		}
		for _, f := range families {
			addr, gw := f.of(a)
			p := f.inside(in)
			if addr == "" || p == "" {
				continue
			}
			src := fmt.Sprintf("iifname %s %s saddr %s", quote(a.Bridge), f.ip, addr)
			if a.Mark != 0 {
				r("eg_mark", "%s %s daddr != %s meta mark set %d", src, f.ip, p, a.Mark)
				continue
			}
			if gw == "" {
				continue
			}
			r("eg_pre", "%s %s daddr %s return", src, f.ip, p)
			r("eg_pre", "%s %s daddr @deny%s %s daddr != @allow%s return", src, f.ip, f.suffix, f.ip, f.suffix) // wl_out refuses it
			if a.Strict {
				r("eg_pre", "%s %s saddr . %s daddr != @egcidr%s %s saddr . %s daddr != @egdns%s return", src, f.ip, f.ip, f.suffix, f.ip, f.ip, f.suffix)
			}
			to := gw
			if f.suffix == "6" {
				to = "[" + gw + "]"
			}
			r("eg_pre", "%s meta l4proto tcp dnat %s to %s:%d", src, f.ip, to, a.Redirect)
		}
	}
}

// syncPaths brings up the l3 paths workloads use and removes those nobody
// lists. Callers hold n.mu.
func (n *network) syncPaths(ctx context.Context) error {
	if err := n.raisePaths(ctx, n.workloadPaths()); err != nil {
		return err
	}
	n.dropPaths(ctx)
	return nil
}

// workloadPaths lists the ids of the l3 paths workloads use.
func (n *network) workloadPaths() []string {
	var ids []string
	for _, as := range n.atts {
		if path := as.a.GetEgress().GetPath(); path.GetWireguard() != nil {
			ids = append(ids, path.Id)
		}
	}
	return ids
}

// notePaths keeps the newest content of each l3 path, for every workload and
// host path holder that lists it. Newest is the last content a sender had not
// sent before (had is what it sent last time): a sender repeating an older one
// changes nothing, so two of them never make the device flap. undo forgets what
// did not come up. Callers hold n.mu.
func (n *network) notePaths(had, now []*networkv1.EgressPath) (undo func()) {
	before := maps.Clone(n.pathWG)
	for _, p := range now {
		known := slices.ContainsFunc(had, func(h *networkv1.EgressPath) bool { return proto.Equal(h, p) })
		if p.GetWireguard() != nil && (!known || n.pathWG[p.Id] == nil) {
			n.pathWG[p.Id] = clone(p.Wireguard)
		}
	}
	return func() {
		for id, spec := range n.applied {
			if proto.Equal(spec.WG, n.pathWG[id]) {
				before[id] = spec.WG
			}
		}
		n.pathWG = before
	}
}

// raisePaths brings up these l3 paths; those already up cost nothing. When one
// fails with new keys or a new peer, what it ran with before comes back.
// Callers hold n.mu.
func (n *network) raisePaths(ctx context.Context, ids []string) error {
	// Table, mark and priority bases are settings. All old numbers go before a
	// new one is used: moved bases overlap, and an old rule would send one
	// path's packets to another's gateway.
	for id, old := range n.applied {
		if old != n.pathSpec(n.paths[id], old.WG) {
			if err := n.dp.deletePath(context.WithoutCancel(ctx), old); err != nil {
				return fmt.Errorf("move egress path %s (%s) to the new settings: %w", id, old.Dev, err)
			}
			delete(n.applied, id)
		}
	}
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		wg := n.pathWG[id]
		old, had := n.applied[id]
		if had && proto.Equal(old.WG, wg) {
			continue
		}
		i, ok := n.paths[id]
		if !ok {
			used := map[int]bool{}
			for _, x := range n.paths {
				used[x] = true
			}
			for i = 0; used[i]; i++ {
			}
			n.paths[id] = i
		}
		spec := n.pathSpec(i, wg)
		if checkIfname(spec.Dev) != nil {
			return fmt.Errorf("egress path device name %q is too long: shorten namePrefix", spec.Dev)
		}
		if had {
			// Start from a clean device. Its rules stay (pathRules): until the new
			// one is up, marked packets fail instead of leaving through the host.
			_ = n.dp.deleteLink(ctx, old.Dev)
		}
		err := n.dp.ensurePath(ctx, spec)
		if err == nil {
			n.applied[id] = spec
			continue
		}
		delete(n.applied, id)
		if had {
			back := context.WithoutCancel(ctx) // also when the caller gave up
			_ = n.dp.deleteLink(back, old.Dev)
			if berr := n.dp.ensurePath(back, old); berr == nil {
				n.applied[id] = old
			} else {
				n.env.Logger.Warn("an egress path did not come back after a failed change: its traffic is refused until it does", "path", id, "device", old.Dev, "err", berr)
			}
		}
		return fmt.Errorf("bring up egress path %s (%s): %w", id, spec.Dev, err)
	}
	return nil
}

// listedPaths are the l3 paths a workload or a holder lists.
func (n *network) listedPaths() map[string]bool {
	listed := map[string]bool{}
	for _, id := range n.workloadPaths() {
		listed[id] = true
	}
	for _, paths := range n.hosts {
		for _, p := range paths {
			listed[p.Id] = true
		}
	}
	return listed
}

// dropPaths removes the l3 paths no workload and no holder lists. Callers hold n.mu.
func (n *network) dropPaths(ctx context.Context) {
	listed := n.listedPaths()
	for id, i := range n.paths {
		if listed[id] {
			continue
		}
		delete(n.applied, id)
		if err := n.dp.deletePath(context.WithoutCancel(ctx), n.pathSpec(i, nil)); err != nil {
			// Its index stays taken, so no other path gets a device with this one's keys.
			n.env.Logger.Warn("remove an unused egress path: tried again at the next change", "path", id, "err", err)
			continue
		}
		delete(n.paths, id)
		delete(n.pathWG, id)
	}
}

// pathRules are the `ip` commands for a path's rules in one family, in order,
// run once its table has its routes. A "rule del" removes one match and is
// repeated until none is left, whatever priority an earlier run used. Between
// any two commands a marked packet meets the path's table or the unreachable
// rule behind it, never the main table; at rest it meets both, so a path whose
// device is gone, and its route with it, is closed too.
//
// The oif rule is for sockets of the node bound to the device (hostpaths.go).
func pathRules(p pathSpec, fam string) [][]string {
	table, mark := strconv.Itoa(int(p.Table)), strconv.Itoa(int(p.Mark))
	prio := min(p.Priority, 32764) // the unreachable rule behind it has to come before main's 32766
	return [][]string{
		{fam, "rule", "del", "fwmark", mark, "unreachable"},
		{fam, "rule", "add", "fwmark", mark, "unreachable", "priority", strconv.Itoa(prio + 1)},
		{fam, "rule", "del", "fwmark", mark, "lookup", table},
		{fam, "rule", "add", "fwmark", mark, "lookup", table, "priority", strconv.Itoa(prio)},
		{fam, "rule", "del", "oif", p.Dev},
		{fam, "rule", "add", "oif", p.Dev, "lookup", table, "priority", strconv.Itoa(prio)},
	}
}

// learn opens the addresses an allowed name resolved to, for the workload
// that asked, before the answer reaches it. A name that a person granted opens
// public addresses only (D386): the deny list holds for it whole, without what
// the node allows anyway, or whoever owns the name could point it at the inside.
func (n *network) learn(client netip.Addr, resp []byte) {
	if !client.IsValid() {
		return
	}
	n.mu.Lock()
	as := n.attOf(client)
	if p := as.policy(); !p.GetAllowlist() || len(p.AllowDomains)+len(p.GrantDomains) == 0 {
		n.mu.Unlock()
		return
	}
	c, p, table := n.cfg.Get(), as.a.GetEgress(), n.table()
	lo, hi := time.Duration(c.EgressDNSMinTTL)*time.Second, time.Duration(c.EgressDNSMaxTTL)*time.Second
	els := slices.DeleteFunc(answersFor(resp, slices.Concat(p.AllowDomains, p.GrantDomains), client, lo, hi), func(e learned) bool { return !n.opens(p, e.Name, e.Addr) })
	els = as.led(els, cmp.Or(c.EgressGrantMax, 1024), c.CounterSetSize) // settings saved by an older version have no such limit
	n.writes.Add(1)
	n.mu.Unlock()
	defer n.writes.Done() // whoever takes something back waits for it: nothing opens behind their back
	if len(els) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := n.dp.allowLearned(ctx, table, els); err != nil {
		n.env.Logger.Warn("egress allow-list: could not open answered addresses", "client", client, "err", err)
	}
}

// attOf is the attachment that has this address; nil: none. Callers hold n.mu.
func (n *network) attOf(addr netip.Addr) *attState {
	for _, as := range n.atts {
		if as.a.Ipv4 == addr.String() || as.a.Ipv6 == addr.String() {
			return as
		}
	}
	return nil
}

func (as *attState) policy() *networkv1.EgressPolicy {
	if as == nil {
		return nil
	}
	return as.a.GetEgress()
}

// opens says whether p lets a workload reach addr as what name leads to. While
// it is not known what the node denies (before the first rules), a grant opens
// nothing. Callers hold n.mu.
func (n *network) opens(p *networkv1.EgressPolicy, name string, addr netip.Addr) bool {
	if allow.Match(p.GetAllowDomains(), name) { // needs no grant
		return true
	}
	return allow.Match(p.GetGrantDomains(), name) && len(n.denied) > 0 &&
		!slices.ContainsFunc(n.denied, func(d netip.Prefix) bool { return d.Contains(addr) || d.Contains(allow.Embedded(addr)) })
}

// ledTo is an address that a workload was let through to, and the name that led there.
type ledTo struct {
	name string
	addr netip.Addr
}

// led notes where names led the workload, and returns what of it opens. Grants
// open at most this many addresses at a time: all workloads share one set, and
// whoever owns a granted name answers with as many as they like. The list itself
// has no such limit: a workload that asks for more than names loses what is open
// once something is taken from it, and asks again. Callers hold n.mu.
func (as *attState) led(els []learned, grants, names int) []learned {
	if as.names == nil {
		as.names, as.granted = map[ledTo]time.Time{}, map[ledTo]time.Time{}
	}
	now := time.Now()
	for in, most := range map[*map[ledTo]time.Time]int{&as.names: names, &as.granted: grants} {
		if len(*in)+len(els) > most {
			maps.DeleteFunc(*in, func(_ ledTo, until time.Time) bool { return until.Before(now) })
		}
	}
	return slices.DeleteFunc(els, func(e learned) bool {
		listed := allow.Match(as.policy().GetAllowDomains(), e.Name)
		in, most := as.granted, grants
		if listed {
			in, most = as.names, names
		}
		to, until := ledTo{e.Name, e.Addr}, now.Add(e.Timeout)
		if _, known := in[to]; !known && len(in) >= most {
			if !listed {
				return true
			}
			clear(in)
		}
		if until.After(in[to]) { // a shorter answer does not close what a longer one opened
			in[to] = until
		}
		return false
	})
}

// forget closes what names opened for a workload and its policy does not cover
// (any more). For one that comes now that is all: another had its address before.
// Callers hold n.mu.
func (n *network) forget(ctx context.Context, as *attState) error {
	n.writes.Wait() // what is being opened now is there then, and nothing more begins
	keep := map[netip.Addr]bool{}
	for _, in := range []map[ledTo]time.Time{as.names, as.granted} {
		maps.DeleteFunc(in, func(to ledTo, until time.Time) bool {
			return until.Before(time.Now()) || !n.opens(as.a.GetEgress(), to.name, to.addr)
		})
		for to := range in {
			keep[to.addr] = true
		}
	}
	var workload []netip.Addr
	for _, s := range []string{as.a.Ipv4, as.a.Ipv6} {
		if a, err := netip.ParseAddr(s); err == nil {
			workload = append(workload, a)
		}
	}
	return n.dp.forgetLearned(ctx, n.table(), workload, keep)
}

// answersFor returns the A and AAAA records of a response whose question
// matches an allowed name (CNAME chains included: the question decides),
// each allowed for its TTL clamped to [lo, hi].
func answersFor(resp []byte, domains []string, client netip.Addr, lo, hi time.Duration) []learned {
	var p dnsmessage.Parser
	if _, err := p.Start(resp); err != nil {
		return nil
	}
	q, err := p.Question()
	if err != nil || !allow.Match(domains, q.Name.String()) {
		return nil
	}
	if err := p.SkipAllQuestions(); err != nil {
		return nil
	}
	name := strings.ToLower(q.Name.String()) // one name, however it is written
	var out []learned
	for {
		h, err := p.AnswerHeader()
		if err != nil {
			break
		}
		ttl := min(max(time.Duration(h.TTL)*time.Second, lo), hi)
		switch h.Type {
		case dnsmessage.TypeA:
			r, err := p.AResource()
			if err == nil && client.Is4() {
				out = append(out, learned{Name: name, Workload: client, Addr: netip.AddrFrom4(r.A), Timeout: ttl})
			}
		case dnsmessage.TypeAAAA:
			r, err := p.AAAAResource()
			if err == nil && client.Is6() {
				out = append(out, learned{Name: name, Workload: client, Addr: netip.AddrFrom16(r.AAAA), Timeout: ttl})
			}
		default:
			if err := p.SkipAnswer(); err != nil {
				return out
			}
		}
	}
	return out
}

// learnedScript is the nft script adding learned pairs.
func learnedScript(table string, els []learned) string {
	var b strings.Builder
	for _, e := range els {
		fam := "4"
		if e.Workload.Is6() {
			fam = "6"
		}
		fmt.Fprintf(&b, "add element inet %s egdns%s { %s . %s timeout %ds }\n", table, fam, e.Workload, e.Addr, int(e.Timeout.Seconds()))
	}
	return b.String()
}

// forgetScript is the nft script that removes what the workloads learned (as
// `nft -j list set` says it), but for the addresses to keep. A pair whose time
// ran out since cannot be deleted, so each is added first (nft's "destroy"
// needs Linux 6.3).
func forgetScript(table string, listed []byte, workloads []netip.Addr, keep map[netip.Addr]bool) (string, error) {
	var doc struct {
		Nftables []struct {
			Set struct {
				Name string            `json:"name"`
				Elem []json.RawMessage `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(listed, &doc); err != nil {
		return "", fmt.Errorf("read what the allow-lists have open: %w", err)
	}
	var b strings.Builder
	for _, x := range doc.Nftables {
		if x.Set.Name != "egdns4" && x.Set.Name != "egdns6" {
			continue
		}
		for _, raw := range x.Set.Elem {
			var e struct {
				Elem struct {
					Val struct {
						Concat []netip.Addr `json:"concat"`
					} `json:"val"`
				} `json:"elem"`
			}
			if err := json.Unmarshal(raw, &e); err != nil || len(e.Elem.Val.Concat) != 2 {
				return "", fmt.Errorf("read what the allow-lists have open: unknown element %s", raw)
			}
			if to := e.Elem.Val.Concat; slices.Contains(workloads, to[0]) && !keep[to[1]] {
				el := fmt.Sprintf("element inet %s %s { %s . %s", table, x.Set.Name, to[0], to[1])
				fmt.Fprintf(&b, "add %s timeout 1s }\ndelete %s }\n", el, el)
			}
		}
	}
	return b.String(), nil
}

// Probe fetches a URL from inside a throwaway attachment with the given
// policy, so the answer shows what a workload of that project would get.
func (n *network) Probe(ctx context.Context, req *connect.Request[networkv1.ProbeRequest]) (*connect.Response[networkv1.ProbeResponse], error) {
	r := req.Msg
	u, err := url.Parse(r.Url)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("/url: %q is not an http(s) URL", r.Url))
	}
	wid := fmt.Sprintf("kild-probe-%d", time.Now().UnixNano())
	res, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: r.NetworkId, WorkloadId: wid, Egress: r.Egress}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no network %q yet: deploy a service in that environment first, which creates it", r.NetworkId))
		}
		return nil, err
	}
	a := res.Msg.Attachment
	defer func() {
		_, _ = n.Detach(context.WithoutCancel(ctx), connect.NewRequest(&networkv1.DetachRequest{AttachmentId: a.Id}))
	}()
	n.mu.Lock()
	ns, seq := n.nets[r.NetworkId], n.atts[a.Id].seq
	n.mu.Unlock()
	gw, _ := netip.ParseAddr(ns.nw.GatewayIpv4)
	timeout := time.Duration(r.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	out := &networkv1.ProbeResponse{}
	status, body, err := n.dp.probe(ctx, n.nsName(seq), gw, r.Url, timeout, n.cfg.Get().EgressProbeBytes)
	if err != nil {
		out.Error = probeHint(err, u.Hostname(), r.GetEgress())
	}
	out.Status, out.Body = uint32(status), body
	return connect.NewResponse(out), nil
}

// probeHint explains a failed probe.
func probeHint(err error, host string, p *networkv1.EgressPolicy) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "refused") && p.GetAllowlist():
		return fmt.Sprintf("the connection to %s was refused: it is not on the egress allow-list. Add it in Project → Egress (%s)", host, msg)
	case strings.Contains(msg, "no such host"):
		return fmt.Sprintf("%s did not resolve through the network's resolver: check dnsUpstreams in the net/bridge settings and the host's /etc/resolv.conf (%s)", host, msg)
	case p.GetPath().GetWireguard() != nil:
		return fmt.Sprintf("the request through the WireGuard egress path failed (%s): check the gateway is up and reachable (Settings → Components → the e/gateway instance shows its last handshake), and that UDP to its port is allowed", msg)
	}
	return fmt.Sprintf("the request failed (%s): check this host can reach the internet (curl %s from the host)", msg, host)
}
