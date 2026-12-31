package conformance

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/netip"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

func networkClient(t *T) networkv1connect.NetworkServiceClient {
	c := t.Conn()
	return networkv1connect.NewNetworkServiceClient(c.HTTPClient, c.BaseURL)
}

func netSpec(name string) *networkv1.NetworkSpec {
	id := randID()
	return &networkv1.NetworkSpec{Id: "conf-" + name + "-" + id, ProjectId: "conf-project", EnvironmentId: "conf-env-" + id, Ipv4: true}
}

// netEnsure creates a network and removes it (and its attachments) after the scenario.
func netEnsure(t *T, s *networkv1.NetworkSpec) *networkv1.Network {
	c := networkClient(t)
	res, err := c.EnsureNetwork(t.Context(), connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: s}))
	t.Must(err, "EnsureNetwork")
	t.Cleanup(func() {
		if res, err := c.ListAttachments(t.Context(), connect.NewRequest(&networkv1.ListAttachmentsRequest{NetworkId: s.Id})); err == nil {
			for _, a := range res.Msg.Attachments {
				_, _ = c.Detach(t.Context(), connect.NewRequest(&networkv1.DetachRequest{AttachmentId: a.Id}))
			}
		}
		_, _ = c.DeleteNetwork(t.Context(), connect.NewRequest(&networkv1.DeleteNetworkRequest{Id: s.Id}))
	})
	return res.Msg.Network
}

func netAttach(t *T, networkID, workloadID string) *networkv1.Attachment {
	res, err := networkClient(t).Attach(t.Context(), connect.NewRequest(&networkv1.AttachRequest{NetworkId: networkID, WorkloadId: workloadID, Aliases: []string{workloadID}}))
	t.Must(err, "Attach")
	return res.Msg.Attachment
}

func netAttachments(t *T, networkID string) []*networkv1.Attachment {
	res, err := networkClient(t).ListAttachments(t.Context(), connect.NewRequest(&networkv1.ListAttachmentsRequest{NetworkId: networkID}))
	t.Must(err, "ListAttachments")
	return res.Msg.Attachments
}

func init() {
	Register("network",
		Scenario{Name: "capabilities", Description: "capabilities name an address family and at least one attachment kind", Run: func(t *T) {
			res, err := networkClient(t).GetCapabilities(t.Context(), connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			c := res.Msg.Capabilities
			if c == nil || !c.Ipv4 && !c.Ipv6 || len(c.AttachmentKinds) == 0 {
				t.Errorf("incomplete capabilities: %v", c)
			}
		}},
		Scenario{Name: "validate", Description: "Validate accepts a good spec and rejects one without an id, by JSON pointer", Run: func(t *T) {
			c := networkClient(t)
			res, err := c.Validate(t.Context(), connect.NewRequest(&networkv1.ValidateRequest{Spec: netSpec("validate")}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("valid spec rejected at %q: %s", e.Path, e.Message)
			}
			bad := netSpec("validate")
			bad.Id = ""
			res, err = c.Validate(t.Context(), connect.NewRequest(&networkv1.ValidateRequest{Spec: bad}))
			t.Must(err, "Validate")
			errs := res.Msg.Diagnostics.GetErrors()
			if len(errs) == 0 || errs[0].Path != "/id" {
				t.Errorf("a spec without an id should fail at /id, got %v", errs)
			}
		}},
		Scenario{Name: "ensure-idempotent", Description: "EnsureNetwork twice returns the same addresses", Run: func(t *T) {
			s := netSpec("ensure")
			a := netEnsure(t, s)
			b := netEnsure(t, s)
			if a.Ipv4Cidr == "" || a.Ipv4Cidr != b.Ipv4Cidr || a.GatewayIpv4 != b.GatewayIpv4 {
				t.Errorf("second EnsureNetwork changed the network: %v then %v", a, b)
			}
		}},
		Scenario{Name: "attach-detach", Description: "attachments get distinct addresses inside the network, Attach is idempotent, a network with attachments is not deleted", Run: func(t *T) {
			c := networkClient(t)
			s := netSpec("attach")
			nw := netEnsure(t, s)
			cidr, err := netip.ParsePrefix(nw.Ipv4Cidr)
			t.Must(err, "parse network cidr")
			a := netAttach(t, s.Id, "wl-a")
			b := netAttach(t, s.Id, "wl-b")
			again := netAttach(t, s.Id, "wl-a")
			for _, x := range []*networkv1.Attachment{a, b} {
				ip, err := netip.ParseAddr(x.Ipv4)
				if err != nil || !cidr.Contains(ip) {
					t.Errorf("attachment %s got %q, outside %s", x.WorkloadId, x.Ipv4, cidr)
				}
			}
			if a.Ipv4 == b.Ipv4 {
				t.Errorf("two workloads share %s", a.Ipv4)
			}
			if again.Id != a.Id || again.Ipv4 != a.Ipv4 {
				t.Errorf("second Attach changed the attachment: %v then %v", a, again)
			}
			if n := len(netAttachments(t, s.Id)); n != 2 {
				t.Errorf("ListAttachments has %d entries, want 2", n)
			}
			_, err = c.DeleteNetwork(t.Context(), connect.NewRequest(&networkv1.DeleteNetworkRequest{Id: s.Id}))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Errorf("deleting a network with attachments: got %v, want FailedPrecondition", err)
			}
			for _, x := range []*networkv1.Attachment{a, b} {
				_, err := c.Detach(t.Context(), connect.NewRequest(&networkv1.DetachRequest{AttachmentId: x.Id}))
				t.Must(err, "Detach")
			}
			_, err = c.DeleteNetwork(t.Context(), connect.NewRequest(&networkv1.DeleteNetworkRequest{Id: s.Id}))
			t.Must(err, "DeleteNetwork")
			res, err := c.ListNetworks(t.Context(), connect.NewRequest(&networkv1.ListNetworksRequest{}))
			t.Must(err, "ListNetworks")
			for _, x := range res.Msg.Networks {
				if x.Spec.GetId() == s.Id {
					t.Errorf("network still listed after DeleteNetwork")
				}
			}
		}},
		Scenario{Name: "egress-change", Description: "a running attachment takes over every other egress policy, keeps its address, and says which one it has", Run: func(t *T) {
			c := networkClient(t)
			res, err := c.GetCapabilities(t.Context(), connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !res.Msg.Capabilities.GetEgressAllowlist() {
				t.Skipf("egress_allowlist is false")
			}
			s := netSpec("egress")
			netEnsure(t, s)
			first := netAttach(t, s.Id, "wl-a")
			only := func(cidrs ...string) *networkv1.EgressPolicy {
				return &networkv1.EgressPolicy{Allowlist: true, AllowCidrs: cidrs}
			}
			policies := []*networkv1.EgressPolicy{only("203.0.113.0/24", "198.51.100.0/24"), only("203.0.113.0/24"), nil}
			if res.Msg.Capabilities.GetEgressPaths() {
				l7 := &networkv1.EgressPath{Id: "conf-l7-" + randID(), RedirectTcpPort: 21000}
				policies = append(policies, &networkv1.EgressPolicy{Path: l7}, &networkv1.EgressPolicy{Path: l7, Allowlist: true, AllowCidrs: []string{"203.0.113.0/24"}}, nil)
			}
			if res.Msg.Capabilities.GetEgressGrants() {
				granted := func(names ...string) *networkv1.EgressPolicy {
					return &networkv1.EgressPolicy{Allowlist: true, AllowCidrs: []string{"203.0.113.0/24"}, GrantDomains: names}
				}
				policies = append(policies, granted("repo.example.com"), granted("repo.example.com", "cdn.example.com"), granted("cdn.example.com"), nil)
				for _, bad := range []string{"*.example.com", "10.0.0.1", "localhost"} {
					if _, err := c.Attach(t.Context(), connect.NewRequest(&networkv1.AttachRequest{NetworkId: s.Id, WorkloadId: "wl-a", Egress: granted(bad)})); connect.CodeOf(err) != connect.CodeInvalidArgument {
						t.Errorf("a grant of %s, which is not one exact name: want InvalidArgument, got %v", bad, err)
					}
				}
			}
			for i, p := range policies {
				got, err := c.Attach(t.Context(), connect.NewRequest(&networkv1.AttachRequest{NetworkId: s.Id, WorkloadId: "wl-a", Aliases: []string{"wl-a"}, Egress: p}))
				t.Must(err, fmt.Sprintf("Attach with policy %d", i))
				if got.Msg.Attachment.Ipv4 != first.Ipv4 {
					t.Errorf("policy %d moved the attachment from %s to %s", i, first.Ipv4, got.Msg.Attachment.Ipv4)
				}
				if has := netAttachments(t, s.Id); len(has) != 1 || !proto.Equal(has[0].Egress, p) {
					t.Errorf("policy %d: listed as %v, want %v", i, has, p)
				}
			}
		}},
		Scenario{Name: "delete-force", Description: "DeleteNetwork with force detaches live attachments and removes the network", Run: func(t *T) {
			c := networkClient(t)
			s := netSpec("force")
			netEnsure(t, s)
			netAttach(t, s.Id, "wl-f1")
			netAttach(t, s.Id, "wl-f2")
			_, err := c.DeleteNetwork(t.Context(), connect.NewRequest(&networkv1.DeleteNetworkRequest{Id: s.Id, Force: true}))
			t.Must(err, "DeleteNetwork (force)")
			if n := len(netAttachments(t, s.Id)); n != 0 {
				t.Errorf("%d attachments left after a forced delete", n)
			}
			res, err := c.ListNetworks(t.Context(), connect.NewRequest(&networkv1.ListNetworksRequest{}))
			t.Must(err, "ListNetworks")
			for _, x := range res.Msg.Networks {
				if x.Spec.GetId() == s.Id {
					t.Errorf("network still listed after a forced DeleteNetwork")
				}
			}
		}},
		Scenario{Name: "node-services", Description: "SetServices answers the gateway, is idempotent, refuses bad ports and names, and clears", Run: func(t *T) {
			c := networkClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetServices() {
				t.Skipf("no node services")
			}
			s := netSpec("services")
			nw := netEnsure(t, s)
			set := func(id string, svcs ...*networkv1.NodeService) (*connect.Response[networkv1.SetServicesResponse], error) {
				return c.SetServices(t.Context(), connect.NewRequest(&networkv1.SetServicesRequest{NetworkId: id, Services: svcs}))
			}
			kv := &networkv1.NodeService{Aliases: []string{"kv-sessions"}, Port: 6379, TargetPort: 7691}
			for range 2 {
				res, err := set(s.Id, kv, &networkv1.NodeService{Aliases: []string{"queue"}, Port: 80, TargetPort: 7692})
				t.Must(err, "SetServices")
				if res.Msg.GatewayIpv4 == "" || res.Msg.GatewayIpv4 != nw.GatewayIpv4 {
					t.Errorf("SetServices answers gateway %q, the network's is %q", res.Msg.GatewayIpv4, nw.GatewayIpv4)
				}
			}
			for name, bad := range map[string][]*networkv1.NodeService{
				"the resolver's port": {{Aliases: []string{"a"}, Port: 53, TargetPort: 1}},
				"no name":             {{Port: 80, TargetPort: 7692}},
				"a bad name":          {{Aliases: []string{"Not A Label"}, Port: 80, TargetPort: 7692}},
				"one port twice":      {kv, {Aliases: []string{"b"}, Port: 6379, TargetPort: 7692}},
			} {
				if _, err := set(s.Id, bad...); connect.CodeOf(err) != connect.CodeInvalidArgument {
					t.Errorf("%s: want InvalidArgument, got %v", name, err)
				}
			}
			if _, err := set("no-such-network", kv); connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("an unknown network: want NotFound, got %v", err)
			}
			_, err = set("no-such-network")
			t.Must(err, "clearing an unknown network's services")
			_, err = set(s.Id)
			t.Must(err, "clearing the services")
		}},
		Scenario{Name: "host-paths", Description: "SetHostPaths answers one device per path in the request's order, shares it between holders while one lists it, and refuses what a process of the node cannot use", Run: func(t *T) {
			c := networkClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetHostPaths() {
				t.Skipf("no host paths")
			}
			a, b := "conf-a-"+randID(), "conf-b-"+randID()
			// Valid keys, and an address reserved for documentation: the device comes up, no handshake is needed.
			path := func(id string, n byte) *networkv1.EgressPath {
				key := func(k byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{k}, 32)) }
				return &networkv1.EgressPath{Id: id, Wireguard: &networkv1.WireGuardPath{PrivateKey: key(n), PeerPublicKey: key(n + 1),
					Endpoint: "192.0.2.1:51820", Address: fmt.Sprintf("10.73.%d.2/32", n)}}
			}
			set := func(holder string, paths ...*networkv1.EgressPath) ([]*networkv1.HostPath, error) {
				res, err := c.SetHostPaths(t.Context(), connect.NewRequest(&networkv1.SetHostPathsRequest{Holder: holder, Paths: paths}))
				if err != nil {
					return nil, err
				}
				return res.Msg.Paths, nil
			}
			t.Cleanup(func() {
				_, _ = set(a)
				_, _ = set(b)
			})
			p1, p2 := path("conf-1-"+randID(), 11), path("conf-2-"+randID(), 21)
			first, err := set(a, p2, p1)
			t.Must(err, "SetHostPaths")
			if len(first) != 2 || first[0].Id != p2.Id || first[1].Id != p1.Id {
				t.Fatalf("want %s then %s, as asked, got %v", p2.Id, p1.Id, first)
			}
			dev2, dev1 := first[0].Device, first[1].Device
			if dev1 == "" || dev2 == "" || dev1 == dev2 {
				t.Fatalf("two paths need two devices, got %q and %q", dev1, dev2)
			}
			// same checks that a holder asking for both gets the devices of the first answer.
			same := func(when, holder string) {
				got, err := set(holder, p1, p2)
				t.Must(err, "SetHostPaths "+when)
				if len(got) != 2 || got[0].Id != p1.Id || got[0].Device != dev1 || got[1].Id != p2.Id || got[1].Device != dev2 {
					t.Errorf("%s: want %s on %s and %s on %s, got %v", when, p1.Id, dev1, p2.Id, dev2, got)
				}
			}
			same("again, in another order", a)
			same("by a second holder", b)
			if got, err := set(a); err != nil || len(got) != 0 {
				t.Errorf("an empty set: got %v, %v, want nothing", got, err)
			}
			same("after the first holder let go", b)

			l7, other, noID := &networkv1.EgressPath{Id: p1.Id, RedirectTcpPort: 7800}, path(p1.Id, 31), path("", 11)
			badKey := path(p1.Id, 11)
			badKey.Wireguard.PrivateKey = "not a key"
			for _, bad := range []struct {
				name, holder string
				paths        []*networkv1.EgressPath
			}{
				{"no holder", "", []*networkv1.EgressPath{p1}},
				{"an l7 path", b, []*networkv1.EgressPath{l7}},
				{"a path without an id", b, []*networkv1.EgressPath{noID}},
				{"a path without a tunnel", b, []*networkv1.EgressPath{{Id: p1.Id}}},
				{"a bad key", b, []*networkv1.EgressPath{badKey}},
				{"one id with two contents", b, []*networkv1.EgressPath{p1, other}},
			} {
				if _, err := set(bad.holder, bad.paths...); connect.CodeOf(err) != connect.CodeInvalidArgument {
					t.Errorf("%s: want InvalidArgument, got %v", bad.name, err)
				}
			}
			same("after refused requests", b)
		}},
		Scenario{Name: "watch-traffic", Description: "WatchTraffic samples every wire once, with a < b", Run: func(t *T) {
			c := networkClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetTrafficCounters() {
				t.Skipf("no traffic counters")
			}
			s := netSpec("traffic")
			netEnsure(t, s)
			netAttach(t, s.Id, "wl-z")
			netAttach(t, s.Id, "wl-y")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			stream, err := c.WatchTraffic(ctx, connect.NewRequest(&networkv1.WatchTrafficRequest{NetworkId: s.Id, IntervalMs: 50}))
			t.Must(err, "WatchTraffic")
			defer func() { _ = stream.Close() }()
			samples, last := 0, uint64(0)
			for samples < 2 && stream.Receive() {
				samples++
				w := stream.Msg().Wires
				if len(w) != 1 || w[0].A != "wl-y" || w[0].B != "wl-z" {
					t.Fatalf("want one wire wl-y→wl-z, got %v", w)
				}
				if w[0].AToBBytes < last {
					t.Errorf("a→b byte total went down from %d to %d within one stream", last, w[0].AToBBytes)
				}
				last = w[0].AToBBytes
			}
			if samples < 2 {
				t.Errorf("got %d samples, want a stream: %v", samples, stream.Err())
			}
		}},
		Scenario{Name: "survive-restart", Description: "networks and addresses survive a component restart", Run: func(t *T) {
			s := netSpec("restart")
			nw := netEnsure(t, s)
			a := netAttach(t, s.Id, "wl-r")
			t.Restart()
			res, err := networkClient(t).ListNetworks(t.Context(), connect.NewRequest(&networkv1.ListNetworksRequest{}))
			t.Must(err, "ListNetworks")
			found := false
			for _, x := range res.Msg.Networks {
				if x.Spec.GetId() == s.Id {
					found = true
					if x.Ipv4Cidr != nw.Ipv4Cidr {
						t.Errorf("network moved from %s to %s across the restart", nw.Ipv4Cidr, x.Ipv4Cidr)
					}
				}
			}
			if !found {
				t.Fatalf("network %s lost across the restart", s.Id)
			}
			att := netAttachments(t, s.Id)
			if len(att) != 1 || att[0].Ipv4 != a.Ipv4 {
				t.Errorf("attachment lost or renumbered across the restart: had %v, now %v", a, att)
			}
		}},
	)
}
