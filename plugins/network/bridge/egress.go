package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/net/dns/dnsmessage"
	"google.golang.org/protobuf/encoding/protojson"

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
			p := f.cidrs(in)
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

// syncPaths brings up the l3 paths attachments use and removes the rest.
// Callers hold n.mu.
func (n *network) syncPaths(ctx context.Context) error {
	want := map[string]*networkv1.WireGuardPath{}
	for _, as := range n.sortedAtts("") {
		if path := as.a.GetEgress().GetPath(); path.GetWireguard() != nil {
			want[path.Id] = path.GetWireguard()
		}
	}
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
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
		wg := want[id]
		raw, _ := protojson.Marshal(wg)
		sum := sha256.Sum256(raw)
		hash := hex.EncodeToString(sum[:])
		if n.applied[id] == hash {
			continue
		}
		spec := n.pathSpec(i, wg)
		if checkIfname(spec.Dev) != nil {
			return fmt.Errorf("egress path device name %q is too long: shorten namePrefix", spec.Dev)
		}
		if _, had := n.applied[id]; had { // keys or peer changed: start from a clean device
			_ = n.dp.deletePath(ctx, spec)
		}
		if err := n.dp.ensurePath(ctx, spec); err != nil {
			return fmt.Errorf("bring up egress path %s (%s): %w", id, spec.Dev, err)
		}
		n.applied[id] = hash
	}
	for id, i := range n.paths {
		if _, ok := want[id]; ok {
			continue
		}
		if err := n.dp.deletePath(ctx, n.pathSpec(i, nil)); err != nil {
			n.env.Logger.Warn("remove an unused egress path", "path", id, "err", err)
		}
		delete(n.paths, id)
		delete(n.applied, id)
	}
	return nil
}

// learn opens the addresses an allowed name resolved to, for the workload
// that asked, before the answer reaches it.
func (n *network) learn(client netip.Addr, resp []byte) {
	if !client.IsValid() {
		return
	}
	n.mu.Lock()
	var domains []string
	for _, as := range n.atts {
		p := as.a.GetEgress()
		if !p.GetAllowlist() || len(p.AllowDomains) == 0 {
			continue
		}
		if as.a.Ipv4 == client.String() || as.a.Ipv6 == client.String() {
			domains = p.AllowDomains
			break
		}
	}
	c := n.cfg.Get()
	table := n.table()
	n.mu.Unlock()
	if len(domains) == 0 {
		return
	}
	els := answersFor(resp, domains, client, time.Duration(c.EgressDNSMinTTL)*time.Second, time.Duration(c.EgressDNSMaxTTL)*time.Second)
	if len(els) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := n.dp.allowLearned(ctx, table, els); err != nil {
		n.env.Logger.Warn("egress allow-list: could not open answered addresses", "client", client, "err", err)
	}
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
				out = append(out, learned{Workload: client, Addr: netip.AddrFrom4(r.A), Timeout: ttl})
			}
		case dnsmessage.TypeAAAA:
			r, err := p.AAAAResource()
			if err == nil && client.Is6() {
				out = append(out, learned{Workload: client, Addr: netip.AddrFrom16(r.AAAA), Timeout: ttl})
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
