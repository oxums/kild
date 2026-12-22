package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/network/internal/mesh"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

// meshState is the pretend network between nodes (D353): the same checks and
// generations as net/bridge, peers that all answer within a few milliseconds
// but the ones the config calls silent.
type meshState struct {
	key   string
	req   *networkv1.SetMeshRequest
	names *networkv1.SetRemoteNamesRequest
	since time.Time // of the peers' first answer
}

type savedMesh struct {
	Key   string          `json:"key"`
	Mesh  json.RawMessage `json:"mesh,omitempty"`
	Names json.RawMessage `json:"names,omitempty"`
}

func (m *meshState) load(s *savedMesh) error {
	if s == nil {
		return nil
	}
	m.key, m.since = s.Key, time.Now()
	if len(s.Mesh) > 0 {
		m.req = &networkv1.SetMeshRequest{}
		if err := protojson.Unmarshal(s.Mesh, m.req); err != nil {
			return err
		}
	}
	if len(s.Names) > 0 {
		m.names = &networkv1.SetRemoteNamesRequest{}
		return protojson.Unmarshal(s.Names, m.names)
	}
	return nil
}

func (m *meshState) saved() *savedMesh {
	if m.key == "" && m.names == nil {
		return nil
	}
	s := &savedMesh{Key: m.key}
	if m.req != nil {
		s.Mesh, _ = protojson.Marshal(m.req)
	}
	if m.names != nil {
		s.Names, _ = protojson.Marshal(m.names)
	}
	return s
}

// checkRange refuses an assigned range that another network or the host has. Callers hold n.mu.
func (n *network) checkRange(nw *networkv1.Network, p netip.Prefix) error {
	if !p.IsValid() || nw.GetIpv4Cidr() == p.String() {
		return nil
	}
	var taken []string
	for _, x := range n.networks {
		if x != nw {
			taken = append(taken, x.Ipv4Cidr)
		}
	}
	for _, s := range append(taken, n.cfg.Get().HostNetworks...) {
		if q, err := netip.ParsePrefix(s); err == nil && q.Overlaps(p) {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the range %s assigned to this environment overlaps %s, which is in use on this machine", p, q))
		}
	}
	return nil
}

func (n *network) SetMesh(_ context.Context, req *connect.Request[networkv1.SetMeshRequest]) (*connect.Response[networkv1.SetMeshResponse], error) {
	r := req.Msg
	n.mu.Lock()
	defer n.mu.Unlock()
	m := &n.mesh
	if m.key == "" && r.Enabled {
		k, err := mesh.NewKey()
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		m.key = k
	}
	if m.req == nil || r.Generation > m.req.Generation {
		if err := mesh.Check(r, mesh.PublicKey(m.key)); err != nil {
			return nil, err
		}
		if m.req == nil {
			m.since = time.Now()
		}
		m.req = clone(r)
		m.req.Probe = nil
		if err := n.save(); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	c := n.cfg.Get()
	st := &networkv1.MeshStatus{Generation: m.req.Generation, PublicKey: mesh.PublicKey(m.key), Ipv6Forwarding: true, HostNetworks: c.HostNetworks}
	if p, ok := meshProblems[c.MeshProblem]; ok {
		st.Problem, st.Message = p, "pretend: "+c.MeshProblem
		return connect.NewResponse(&networkv1.SetMeshResponse{Status: st}), nil
	}
	if !m.req.Enabled {
		return connect.NewResponse(&networkv1.SetMeshResponse{Status: st}), nil
	}
	st.ListenPort, st.Mtu = m.req.ListenPort, m.req.Mtu
	now := time.Now()
	for _, p := range m.req.Peers {
		s := &networkv1.MeshPeerStatus{NodeId: p.NodeId, SilentMs: -1}
		if len(p.Endpoints) > 0 {
			s.Endpoint = p.Endpoints[0]
		}
		if !slices.Contains(c.MeshSilent, p.NodeId) {
			s.LastHandshakeMs, s.SilentMs, s.Arriving = m.since.UnixMilli(), 0, true
			s.RxBytes = uint64(now.Sub(m.since).Seconds() * 2000)
			s.TxBytes = s.RxBytes
		}
		if s.SilentMs == 0 || len(p.Allowed) == 0 { // over the relay an answer takes longer
			s.RttMicros = uint32(1000 + 2000*sim.Bursty(sim.Seed(p.NodeId), now, time.Minute)) //nolint:gosec // 1000 to 3000
		}
		st.Peers = append(st.Peers, s)
	}
	return connect.NewResponse(&networkv1.SetMeshResponse{Status: st}), nil
}

var meshProblems = map[string]networkv1.MeshProblem{
	"no-tools": networkv1.MeshProblem_MESH_PROBLEM_NO_TOOLS, "no-module": networkv1.MeshProblem_MESH_PROBLEM_NO_MODULE, "no-port": networkv1.MeshProblem_MESH_PROBLEM_NO_PORT,
}

func (n *network) SetRemoteNames(_ context.Context, req *connect.Request[networkv1.SetRemoteNamesRequest]) (*connect.Response[networkv1.SetRemoteNamesResponse], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := &n.mesh
	if m.names == nil || req.Msg.Generation > m.names.Generation {
		m.names = clone(req.Msg)
		if err := n.save(); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&networkv1.SetRemoteNamesResponse{Generation: m.names.Generation}), nil
}
