package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/network/internal/services"
)

// Node services (D316): a listener of this node that workloads of one network
// reach as <alias>.internal, on the gateway's address and the port clients
// expect (6379, 80). The port is translated to the listener's own in nat
// prerouting, so nothing has to be free on the host, and the listener reads
// the network from its local address, as the resolver does.

// SetServices makes a network's node services match the request.
func (n *network) SetServices(ctx context.Context, req *connect.Request[networkv1.SetServicesRequest]) (*connect.Response[networkv1.SetServicesResponse], error) {
	r := req.Msg
	if err := services.Check(r); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.broken != nil {
		return nil, connect.NewError(connect.CodeUnavailable, n.broken)
	}
	ns, ok := n.nets[r.NetworkId]
	if !ok {
		if len(r.Services) == 0 {
			return connect.NewResponse(&networkv1.SetServicesResponse{}), nil
		}
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no network %q: call EnsureNetwork first", r.NetworkId))
	}
	if len(r.Services) > 0 && ns.nw.GatewayIpv4 == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the network has no IPv4 gateway, which node services listen on: recreate it with IPv4"))
	}
	var want *networkv1.SetServicesRequest
	if len(r.Services) > 0 {
		want = clone(r)
	}
	if !proto.Equal(ns.services, want) {
		old := ns.services
		ns.services = want
		if err := n.applyRules(ctx); err != nil {
			ns.services = old
			return nil, internal(err)
		}
		if err := n.save(); err != nil {
			return nil, internal(err)
		}
		n.env.Logger.Info("node services set", "network", r.NetworkId, "services", len(r.Services))
	}
	return connect.NewResponse(&networkv1.SetServicesResponse{GatewayIpv4: ns.nw.GatewayIpv4}), nil
}

// serviceAddr answers a node service's name with the gateway. Callers hold n.mu.
func (n *network) serviceAddr(networkID, alias string) (netip.Addr, bool) {
	ns := n.nets[networkID]
	if ns == nil {
		return netip.Addr{}, false
	}
	for _, s := range ns.services.GetServices() {
		for _, a := range s.Aliases {
			if a == alias {
				gw, err := netip.ParseAddr(ns.nw.GatewayIpv4)
				return gw, err == nil
			}
		}
	}
	return netip.Addr{}, false
}

// renderServices translates and accepts the node services' ports, for a
// network's workloads and its kild connect peers. Before the l7 egress
// redirects, which skip the environment networks anyway. Workloads of the same
// environment on other nodes come through the tunnel, where WireGuard vouches
// for their addresses (renderMesh lets them in).
func renderServices(r func(string, string, ...any), in ruleInput) {
	in4 := func(chain, dev string, n ruleNet) {
		for _, p := range n.Services {
			r("eg_pre", "iifname %s ip daddr %s tcp dport %d dnat ip to %s:%d", quote(dev), n.GW4, p[0], n.GW4, p[1])
			r(chain, "iifname %s ip daddr %s tcp dport %d accept", quote(dev), n.GW4, p[1])
		}
	}
	for _, n := range in.Nets {
		in4("host_in", n.Bridge, n)
		for _, c := range in.Connect {
			if c.Bridge == n.Bridge {
				in4("cn_in", c.Dev, n)
			}
		}
		if from := in.Mesh.from(n.Bridge); from != "" {
			for _, p := range n.Services {
				r("eg_pre", "iifname %s ip saddr %s ip daddr %s tcp dport %d dnat ip to %s:%d", quote(in.Mesh.Dev), from, n.GW4, p[0], n.GW4, p[1])
			}
		}
	}
}
