package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/network/bridge/hostpath"
)

// Host paths (D341): l3 egress paths for a process of the node itself. f/wasm
// makes its functions' requests from the host's namespace, on sockets bound to
// the path's WireGuard device (SO_BINDTODEVICE). Workloads and holders share a
// path's device, table and rules (egress.go).
//
// A bound socket never leaves through another interface, whatever the rules say:
//   - IPv4 takes only routes on the bound device, and when it finds none, or an
//     unreachable one, it sends out of that device all the same
//     (ip_route_output_key_hash_rcu, fib_lookup_good_nhc).
//   - IPv6 takes only routes on the bound device, else connect fails with
//     "network is unreachable" (RT6_LOOKUP_F_IFACE, rt6_score_route).
//   - A device that is gone fails with "no such device", also for a socket still
//     bound to it: the socket keeps the index, which a new device does not get.
//   - Only the node's own addresses are exempt: they go to loopback, where a TCP
//     socket bound to another device gets no answer (inet_match).
//
// So `ip rule oif` is not what closes it. It makes the tunnel's default route
// found, which IPv6 needs, and the source is then the tunnel's address: the
// device's own for IPv4, the outgoing interface's (RFC 6724 rule 5) for IPv6.
//
// nft.go leaves this traffic alone: its hooks look at the bridges only, and it
// masquerades the networks' ranges only. The node's deny list is for workloads,
// so a holder checks destinations itself. Replies pass reverse-path filtering
// because ensurePath sets the device to loose.

// SetHostPaths makes a holder's l3 paths exactly those listed. When one cannot
// be brought up, the error says which and why, the holder keeps the set it had
// with every device still up, and nothing is saved: the same request can simply
// be sent again. A path that failed with new keys goes back to the old ones.
func (n *network) SetHostPaths(ctx context.Context, req *connect.Request[networkv1.SetHostPathsRequest]) (*connect.Response[networkv1.SetHostPathsResponse], error) {
	r := req.Msg
	if err := hostpath.Check(r); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.broken != nil {
		return nil, connect.NewError(connect.CodeUnavailable, n.broken)
	}
	old, want := n.hosts[r.Holder], clone(r).Paths
	undo := n.notePaths(old, want)
	n.setHolder(r.Holder, want)
	fail := func(err error) error {
		n.setHolder(r.Holder, old)
		undo()
		n.dropPaths(ctx)
		return err
	}
	if err := n.raisePaths(ctx, pathIDs(want)); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fail(fmt.Errorf("%s keeps the egress paths it had: %w", r.Holder, err)))
	}
	if !slices.EqualFunc(old, want, func(a, b *networkv1.EgressPath) bool { return proto.Equal(a, b) }) {
		if err := n.save(); err != nil {
			return nil, internal(fail(err))
		}
		n.env.Logger.Info("host paths set", "holder", r.Holder, "paths", len(want))
	}
	n.dropPaths(ctx) // last, so a failure above leaves the old devices up
	out := &networkv1.SetHostPathsResponse{}
	for _, p := range want {
		out.Paths = append(out.Paths, &networkv1.HostPath{Id: p.Id, Device: n.pathDev(n.paths[p.Id])})
	}
	return connect.NewResponse(out), nil
}

func (n *network) setHolder(holder string, paths []*networkv1.EgressPath) {
	if len(paths) == 0 {
		delete(n.hosts, holder)
		return
	}
	n.hosts[holder] = paths
}

func pathIDs(paths []*networkv1.EgressPath) []string {
	ids := make([]string, len(paths))
	for i, p := range paths {
		ids[i] = p.Id
	}
	return ids
}

// raiseHostPaths brings the holders' paths back at start. A gateway that is
// away must not take the environments' networking down with it, so a failure
// is only logged; the holder's next SetHostPaths tries again and answers why.
// Callers hold n.mu.
func (n *network) raiseHostPaths(ctx context.Context) {
	for _, holder := range slices.Sorted(maps.Keys(n.hosts)) {
		for _, id := range pathIDs(n.hosts[holder]) {
			if err := n.raisePaths(ctx, []string{id}); err != nil {
				n.env.Logger.Warn("a host path did not come back", "holder", holder, "err", err)
			}
		}
	}
}

// loadHostPaths restores the holders' sets and each path's newest content.
func (n *network) loadHostPaths(p persisted) error {
	for _, raw := range p.HostPaths {
		r := &networkv1.SetHostPathsRequest{}
		if err := protojson.Unmarshal(raw, r); err != nil {
			return err
		}
		n.hosts[r.Holder] = r.Paths
	}
	for id, raw := range p.PathConfigs {
		wg := &networkv1.WireGuardPath{}
		if err := protojson.Unmarshal(raw, wg); err != nil {
			return fmt.Errorf("egress path %s: %w", id, err)
		}
		n.pathWG[id] = wg
	}
	for _, as := range n.sortedAtts("") { // a file from before pathConfigs
		if path := as.a.GetEgress().GetPath(); path.GetWireguard() != nil && p.PathConfigs[path.Id] == nil {
			n.pathWG[path.Id] = path.Wireguard
		}
	}
	return nil
}

// saveHostPaths adds what loadHostPaths reads.
func (n *network) saveHostPaths(p *persisted) {
	for _, holder := range slices.Sorted(maps.Keys(n.hosts)) {
		raw, _ := protojson.Marshal(&networkv1.SetHostPathsRequest{Holder: holder, Paths: n.hosts[holder]})
		p.HostPaths = append(p.HostPaths, raw)
	}
	p.PathConfigs = map[string]json.RawMessage{}
	for id := range n.listedPaths() { // not the keys of a path about to be dropped
		p.PathConfigs[id], _ = protojson.Marshal(n.pathWG[id])
	}
}
