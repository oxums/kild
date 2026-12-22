package conformance

import (
	"net/netip"
	"slices"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// The egress suite (kild.egress.v1, D89): an egress component hands out one
// stable path per project and node, describes it honestly and forgets it on release.

func egressClient(t *T) egressv1connect.EgressServiceClient {
	c := t.Conn()
	return egressv1connect.NewEgressServiceClient(c.HTTPClient, c.BaseURL)
}

func egressEnsure(t *T, project string) *egressv1.EnsureResponse {
	res, err := egressClient(t).Ensure(t.Context(), connect.NewRequest(&egressv1.EnsureRequest{ProjectId: project}))
	t.Must(err, "Ensure")
	t.Cleanup(func() {
		_, _ = egressClient(t).Release(t.Context(), connect.NewRequest(&egressv1.ReleaseRequest{ProjectId: project}))
	})
	return res.Msg
}

func egressCaps(t *T) *egressv1.Capabilities {
	res, err := egressClient(t).GetCapabilities(t.Context(), connect.NewRequest(&egressv1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.GetCapabilities()
}

func init() {
	Register("egress",
		Scenario{Name: "capabilities", Description: "capabilities name at least one path kind", Run: func(t *T) {
			if c := egressCaps(t); len(c.GetKinds()) == 0 {
				t.Errorf("no path kinds in %v", c)
			}
		}},
		Scenario{Name: "ensure-path", Description: "Ensure returns a path of a declared kind, with an id and a usable shape", Run: func(t *T) {
			caps := egressCaps(t)
			res := egressEnsure(t, "conf-project-"+randID())
			p := res.GetPath()
			switch {
			case p == nil || p.Id == "":
				t.Fatalf("Ensure returned no path id: %v", res)
			case p.GetWireguard() != nil:
				if !slices.Contains(caps.Kinds, egressv1.PathKind_PATH_KIND_L3) {
					t.Errorf("returned an l3 (WireGuard) path but capabilities only list %v", caps.Kinds)
				}
				wg := p.GetWireguard()
				if wg.PrivateKey == "" || wg.PeerPublicKey == "" || wg.Endpoint == "" {
					t.Errorf("WireGuard path is missing keys or the endpoint: %v", wg)
				}
				if _, err := netip.ParsePrefix(wg.Address); err != nil {
					t.Errorf("WireGuard address %q is not a prefix", wg.Address)
				}
			case p.RedirectTcpPort != 0:
				if !slices.Contains(caps.Kinds, egressv1.PathKind_PATH_KIND_L7) {
					t.Errorf("returned an l7 (proxy) path but capabilities only list %v", caps.Kinds)
				}
			default:
				t.Errorf("path %q is neither WireGuard nor a redirect", p.Id)
			}
			if a := res.PublicAddress; a != "" {
				if _, err := netip.ParseAddr(a); err != nil {
					t.Errorf("public address %q is not an address", a)
				}
			}
		}},
		Scenario{Name: "ensure-idempotent", Description: "the same project gets the same path (and keys) every time", Run: func(t *T) {
			project := "conf-project-" + randID()
			a, b := egressEnsure(t, project), egressEnsure(t, project)
			if a.GetPath().GetId() != b.GetPath().GetId() || a.GetPath().GetWireguard().GetPrivateKey() != b.GetPath().GetWireguard().GetPrivateKey() ||
				a.GetPath().GetRedirectTcpPort() != b.GetPath().GetRedirectTcpPort() {
				t.Errorf("second Ensure changed the path: %v then %v", a.GetPath(), b.GetPath())
			}
		}},
		Scenario{Name: "node-tunnels", Description: "a project's WireGuard path on another node has a key and an address of its own and stays the same, and the server's own is not changed by it", Run: func(t *T) {
			project := "conf-project-" + randID()
			server := egressEnsure(t, project).GetPath()
			if server.GetWireguard() == nil {
				t.Skipf("no WireGuard path: nothing of it is per node")
			}
			ask := func(node string) (*networkv1.EgressPath, error) {
				res, err := egressClient(t).Ensure(t.Context(), connect.NewRequest(&egressv1.EnsureRequest{ProjectId: project, NodeId: node}))
				if connect.CodeOf(err) == connect.CodeFailedPrecondition && node != "" {
					return nil, err
				}
				t.Must(err, "Ensure on node "+node)
				return res.Msg.GetPath(), nil
			}
			a, b := "conf-node-a-"+randID(), "conf-node-b-"+randID()
			pa, _ := ask(a)
			pb, refused := ask(b)
			if again, _ := ask(""); !proto.Equal(server, again) {
				t.Fatalf("asking for other nodes changed the server's own path: %v then %v", server, again)
			}
			if pa == nil || pb == nil {
				t.Skipf("the far end has to learn each node's key first: %v", refused)
			}
			all := []*networkv1.WireGuardPath{server.GetWireguard(), pa.GetWireguard(), pb.GetWireguard()}
			for i, x := range all {
				for _, y := range all[i+1:] {
					if x.GetPrivateKey() == y.GetPrivateKey() || x.GetAddress() == y.GetAddress() {
						t.Errorf("two machines share a key or an address: %s and %s", x.GetAddress(), y.GetAddress())
					}
				}
			}
			for node, was := range map[string]*networkv1.EgressPath{a: pa, b: pb} {
				if now, _ := ask(node); !proto.Equal(was, now) {
					t.Errorf("a second Ensure changed the path of node %s: %v then %v", node, was, now)
				}
			}
		}},
		Scenario{Name: "status-lists-paths", Description: "GetStatus lists an ensured project's path, and Release forgets it", Run: func(t *T) {
			project := "conf-project-" + randID()
			egressEnsure(t, project)
			has := func() bool {
				res, err := egressClient(t).GetStatus(t.Context(), connect.NewRequest(&egressv1.GetStatusRequest{}))
				t.Must(err, "GetStatus")
				return slices.ContainsFunc(res.Msg.Paths, func(p *egressv1.PathStatus) bool { return p.ProjectId == project })
			}
			if !has() {
				t.Fatalf("GetStatus does not list project %s after Ensure", project)
			}
			_, err := egressClient(t).Release(t.Context(), connect.NewRequest(&egressv1.ReleaseRequest{ProjectId: project}))
			t.Must(err, "Release")
			if has() {
				t.Errorf("GetStatus still lists project %s after Release", project)
			}
		}},
		Scenario{Name: "rejects-empty-project", Description: "Ensure without a project id is InvalidArgument", Run: func(t *T) {
			_, err := egressClient(t).Ensure(t.Context(), connect.NewRequest(&egressv1.EnsureRequest{}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("Ensure with no project: got %v, want InvalidArgument", err)
			}
		}},
		Scenario{Name: "survive-restart", Description: "a project keeps its path across a component restart", Run: func(t *T) {
			project := "conf-project-" + randID()
			a := egressEnsure(t, project)
			t.Restart()
			b := egressEnsure(t, project)
			if a.GetPath().GetId() != b.GetPath().GetId() || a.GetPath().GetWireguard().GetPrivateKey() != b.GetPath().GetWireguard().GetPrivateKey() {
				t.Errorf("path changed across the restart: %v then %v", a.GetPath(), b.GetPath())
			}
		}},
	)
}
