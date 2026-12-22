package conformance

import (
	"bytes"
	"encoding/base64"
	"net/netip"

	"connectrpc.com/connect"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

func confKey(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }

// The network between nodes (D353). Every scenario takes the interface away again.
func init() {
	caps := func(t *T) *networkv1.Capabilities {
		res, err := networkClient(t).GetCapabilities(t.Context(), connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
		t.Must(err, "GetCapabilities")
		return res.Msg.Capabilities
	}
	Register("network",
		Scenario{Name: "core-ranges", Description: "a network takes the range the core assigned; when the core assigns another, workloads that are there keep their address and new ones get it", Run: func(t *T) {
			if !caps(t).GetCoreRanges() {
				t.Skipf("the core cannot assign ranges")
			}
			c := networkClient(t)
			s := netSpec("ranges")
			s.Ipv4Cidr = "10.89.201.0/24"
			inside := func(x *networkv1.Attachment, cidr string) {
				ip, err := netip.ParseAddr(x.Ipv4)
				if err != nil || !netip.MustParsePrefix(cidr).Contains(ip) {
					t.Errorf("%s got %q, outside the assigned %s", x.WorkloadId, x.Ipv4, cidr)
				}
			}
			if nw := netEnsure(t, s); nw.Ipv4Cidr != s.Ipv4Cidr {
				t.Fatalf("asked for %s, got %s", s.Ipv4Cidr, nw.Ipv4Cidr)
			}
			first := netAttach(t, s.Id, "wl-1")
			inside(first, s.Ipv4Cidr)
			s.Ipv4Cidr = "10.89.202.0/24"
			if nw := netEnsure(t, s); nw.Ipv4Cidr != s.Ipv4Cidr {
				t.Fatalf("after the change: asked for %s, got %s", s.Ipv4Cidr, nw.Ipv4Cidr)
			}
			if again := netAttach(t, s.Id, "wl-1"); again.Ipv4 != first.Ipv4 {
				t.Errorf("a workload that was there moved from %s to %s", first.Ipv4, again.Ipv4)
			}
			inside(netAttach(t, s.Id, "wl-2"), s.Ipv4Cidr)

			other := netSpec("ranges")
			other.Ipv4Cidr = s.Ipv4Cidr
			_, err := c.EnsureNetwork(t.Context(), connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: other}))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Errorf("a range another network has: want FailedPrecondition, got %v", err)
			}
			other.Ipv4Cidr = "10.89.203.0/25"
			_, err = c.EnsureNetwork(t.Context(), connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: other}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("a range that is not a /24: want InvalidArgument, got %v", err)
			}
		}},
		Scenario{Name: "mesh", Description: "SetMesh answers one public key for good, keeps the newest generation across a restart, and refuses a key or a range with two owners", Run: func(t *T) {
			if !caps(t).GetMesh() {
				t.Skipf("no network between nodes")
			}
			set := func(r *networkv1.SetMeshRequest) (*networkv1.MeshStatus, error) {
				res, err := networkClient(t).SetMesh(t.Context(), connect.NewRequest(r))
				if err != nil {
					return nil, err
				}
				return res.Msg.Status, nil
			}
			peer := func(id string, key byte, addr string, allowed ...string) *networkv1.MeshPeer {
				return &networkv1.MeshPeer{NodeId: id, PublicKey: confKey(key), Address: addr, Endpoints: []string{"192.0.2.1:51871"}, Allowed: allowed}
			}
			want := func(gen uint64, peers ...*networkv1.MeshPeer) *networkv1.SetMeshRequest {
				return &networkv1.SetMeshRequest{Generation: gen, Enabled: true, Address: "10.89.255.2/24", ListenPort: 51871, Mtu: 1420, KeepaliveSeconds: 25,
					DeadAfterSeconds: 180, EndpointTrySeconds: 5, CheckSeconds: 5, Peers: peers, RouterAddress: "10.89.255.1"}
			}
			st, err := set(want(1))
			t.Must(err, "SetMesh")
			t.Cleanup(func() { _, _ = set(&networkv1.SetMeshRequest{Generation: 1 << 62}) })
			if st.PublicKey == "" || st.Generation != 1 {
				t.Fatalf("the first call should make a key and hold generation 1, got %v", st)
			}
			key := st.PublicKey
			st, err = set(want(5, peer("node-a", 1, "10.89.255.1", "10.89.255.1/32", "10.89.204.0/24"), peer("node-b", 2, "10.89.255.3", "10.89.255.3/32")))
			t.Must(err, "SetMesh with peers")
			if st.PublicKey != key || st.Generation != 5 || st.Problem == 0 && len(st.Peers) != 2 {
				t.Errorf("with two peers: got %v", st)
			}
			st, err = set(want(4))
			t.Must(err, "an older generation")
			if st.Generation != 5 {
				t.Errorf("an older generation took over: %d is held, want 5", st.Generation)
			}
			for name, bad := range map[string]*networkv1.SetMeshRequest{
				"one key for two nodes":   want(9, peer("node-a", 1, "10.89.255.1"), peer("node-b", 1, "10.89.255.3")),
				"one range for two nodes": want(9, peer("node-a", 1, "10.89.255.1", "10.89.204.0/24"), peer("node-b", 2, "10.89.255.3", "10.89.204.0/24")),
				"every address":           want(9, peer("node-a", 1, "10.89.255.1", "0.0.0.0/0")),
				"an address outside":      want(9, peer("node-a", 1, "192.168.1.1")),
				"a bad key":               want(9, &networkv1.MeshPeer{NodeId: "node-a", PublicKey: "no key", Address: "10.89.255.1"}),
			} {
				if _, err := set(bad); connect.CodeOf(err) != connect.CodeInvalidArgument {
					t.Errorf("%s: want InvalidArgument, got %v", name, err)
				}
			}
			t.Restart()
			st, err = set(want(5))
			t.Must(err, "SetMesh after a restart")
			if st.PublicKey != key || st.Generation != 5 {
				t.Errorf("across the restart the key or the generation was lost: %v", st)
			}
			names := func(gen uint64) uint64 {
				res, err := networkClient(t).SetRemoteNames(t.Context(), connect.NewRequest(&networkv1.SetRemoteNamesRequest{Generation: gen, TtlSeconds: 5,
					Workloads: []*networkv1.RemoteWorkload{{NetworkId: "conf-net", NodeId: "node-a", Aliases: []string{"api"}, Ipv4: "10.89.204.2"}}}))
				t.Must(err, "SetRemoteNames")
				return res.Msg.Generation
			}
			t.Cleanup(func() {
				_, _ = networkClient(t).SetRemoteNames(t.Context(), connect.NewRequest(&networkv1.SetRemoteNamesRequest{Generation: 1 << 62}))
			})
			if a, b := names(7), names(6); a != 7 || b != 7 {
				t.Errorf("names: generation %d after sending 7, %d after sending 6, want 7 both times", a, b)
			}
		}},
	)
}
