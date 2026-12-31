package fake

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/egress/allow"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/network/bridge/hostpath"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

// Egress (D89) in memory: policies are checked and kept on the attachment,
// counters grow with time, and Probe plays the outside world: it answers
// with the address the traffic would leave from (the gateway's endpoint for
// a WireGuard path, the exit address for a redirect, else this host), and
// refuses destinations an allow-list does not cover, as net/bridge would.

// checkEgress validates a policy the way net/bridge does.
func checkEgress(p *networkv1.EgressPolicy) error {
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
	if path := p.GetPath(); path != nil {
		wg := path.GetWireguard()
		switch {
		case path.Id == "":
			return errors.New("/egress/path/id: an egress path needs a stable id")
		case wg == nil && path.RedirectTcpPort == 0:
			return errors.New("/egress/path: set wireguard or redirectTcpPort")
		case wg != nil && (wg.PrivateKey == "" || wg.PeerPublicKey == "" || wg.Endpoint == "" || wg.Address == ""):
			return errors.New("/egress/path/wireguard: privateKey, peerPublicKey, endpoint and address are required")
		}
	}
	return nil
}

// egressCounters fills a copy's counters: egressKBps per workload, varied
// per workload, growing since the component started.
func (n *network) egressCounters(a *networkv1.Attachment, now time.Time) {
	kbps := n.cfg.Get().EgressKBps
	if kbps <= 0 {
		return
	}
	f := 0.5 + float64(sim.Seed(a.Id)%1000)/1000 // 0.5–1.5× the typical rate
	secs := now.Sub(n.started).Seconds()
	a.EgressTxBytes = uint64(secs * kbps * 1024 * f)
	a.EgressRxBytes = a.EgressTxBytes * 3 // responses are usually bigger than requests
}

// Probe answers with the address the outside would see.
func (n *network) Probe(_ context.Context, req *connect.Request[networkv1.ProbeRequest]) (*connect.Response[networkv1.ProbeResponse], error) {
	r := req.Msg
	if err := checkEgress(r.GetEgress()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	u, err := url.Parse(r.Url)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("/url: %q is not an http(s) URL", r.Url))
	}
	n.mu.Lock()
	_, ok := n.networks[r.NetworkId]
	n.mu.Unlock()
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no network %q: deploy a service in that environment first, which creates it", r.NetworkId))
	}
	c := n.cfg.Get()
	out := &networkv1.ProbeResponse{}
	if c.ProbeBlockAll {
		out.Error = "the request timed out (net/fake probeBlockAll is on): this host seems to have no internet"
		return connect.NewResponse(out), nil
	}
	if p := r.GetEgress(); p.GetAllowlist() && !allowed(p, u.Hostname()) {
		out.Error = fmt.Sprintf("%s is not on the egress allow-list, so the connection was refused: add it (or its address range) in Project → Egress", u.Hostname())
		return connect.NewResponse(out), nil
	}
	addr := c.HostAddress
	if path := r.GetEgress().GetPath(); path != nil {
		if wg := path.GetWireguard(); wg != nil {
			host, _, err := net.SplitHostPort(wg.Endpoint)
			if err != nil {
				host = wg.Endpoint
			}
			addr = host // the gateway masquerades: the outside sees its address
		} else {
			addr = c.ExitAddress
		}
	}
	out.Status, out.Body = 200, addr+"\n"
	return connect.NewResponse(out), nil
}

func allowed(p *networkv1.EgressPolicy, host string) bool {
	if a, err := netip.ParseAddr(host); err == nil {
		for _, c := range p.AllowCidrs {
			if pf, err := netip.ParsePrefix(c); err == nil && pf.Contains(a) {
				return true
			}
		}
		return false
	}
	return allow.Match(p.AllowDomains, host) || allow.Match(p.GrantDomains, host)
}

// SetHostPaths keeps a holder's paths and names a pretend device per path,
// the same one while a holder or a workload lists it.
func (n *network) SetHostPaths(_ context.Context, req *connect.Request[networkv1.SetHostPathsRequest]) (*connect.Response[networkv1.SetHostPathsResponse], error) {
	r := req.Msg
	if err := hostpath.Check(r); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hosts[r.Holder] = clone(r).Paths
	listed := map[string]bool{}
	for _, paths := range n.hosts {
		for _, p := range paths {
			listed[p.Id] = true
		}
	}
	for _, a := range n.attachments {
		listed[a.GetEgress().GetPath().GetId()] = true
	}
	used := map[int]bool{}
	for id, i := range n.hostDevs {
		if listed[id] {
			used[i] = true
		} else {
			delete(n.hostDevs, id)
		}
	}
	out := &networkv1.SetHostPathsResponse{}
	for _, p := range r.Paths {
		i, ok := n.hostDevs[p.Id]
		if !ok {
			for used[i] {
				i++
			}
			n.hostDevs[p.Id], used[i] = i, true
		}
		out.Paths = append(out.Paths, &networkv1.HostPath{Id: p.Id, Device: fmt.Sprintf("kildg%d", i)})
	}
	return connect.NewResponse(out), nil
}
