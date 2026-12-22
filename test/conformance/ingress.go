package conformance

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
)

func ingressClient(t *T) ingressv1connect.IngressServiceClient {
	c := t.Conn()
	return ingressv1connect.NewIngressServiceClient(c.HTTPClient, c.BaseURL)
}

// ingressGen returns a fresh, increasing generation: scenarios share one
// component, and older generations are ignored by contract.
func ingressGen() uint64 { return uint64(time.Now().UnixNano()) }

func ingressRoute(name string) *ingressv1.HttpRoute {
	id := randID()
	return &ingressv1.HttpRoute{
		Id: "conf-" + name + "-" + id, Hosts: []string{name + "-" + id + ".conformance.example.com"}, PathPrefix: "/",
		Endpoints: []*ingressv1.Endpoint{{Address: "10.0.3.7:8080", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1, DeploymentId: "conf-dep", Replica: "0"}},
		Tls:       &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_AUTO},
	}
}

// ingressApply applies a snapshot holding routes and empties the table after the scenario.
func ingressApply(t *T, routes ...*ingressv1.HttpRoute) *ingressv1.ApplyRoutesResponse {
	c := ingressClient(t)
	gen := ingressGen()
	res, err := c.ApplyRoutes(t.Context(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: gen, HttpRoutes: routes}}))
	t.Must(err, "ApplyRoutes")
	if res.Msg.AppliedGeneration != gen {
		t.Fatalf("applied generation %d, want %d", res.Msg.AppliedGeneration, gen)
	}
	t.Cleanup(func() {
		_, _ = c.ApplyRoutes(t.Context(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: ingressGen()}}))
	})
	return res.Msg
}

func ingressStatus(statuses []*ingressv1.RouteStatus, id string) *ingressv1.RouteStatus {
	for _, s := range statuses {
		if s.RouteId == id {
			return s
		}
	}
	return nil
}

// pokeLocal requests each URL every half second, dialling this host whatever
// the URL's name resolves to, until ctx ends.
func pokeLocal(ctx context.Context, urls []string) {
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // the conformance host's own router, any certificate
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(addr)
			var d net.Dialer
			return d.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
		},
	}
	c := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	for ctx.Err() == nil {
		for _, u := range urls {
			if req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil); err == nil {
				if res, err := c.Do(req); err == nil {
					_ = res.Body.Close()
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func init() {
	Register("ingress",
		Scenario{Name: "capabilities", Description: "capabilities state the role and the TLS modes", Run: func(t *T) {
			res, err := ingressClient(t).GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			c := res.Msg.Capabilities
			if c == nil || c.Role == ingressv1.Role_ROLE_UNSPECIFIED || len(c.TlsModes) == 0 {
				t.Errorf("incomplete capabilities: %v", c)
			}
		}},
		Scenario{Name: "validate", Description: "Validate accepts good routes and points at a bad host by JSON pointer", Run: func(t *T) {
			c := ingressClient(t)
			good := ingressRoute("validate")
			res, err := c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{good}}}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("valid route rejected at %q: %s", e.Path, e.Message)
			}
			bad := ingressRoute("validate")
			bad.Hosts = append(bad.Hosts, "not a host!")
			res, err = c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{bad}}}))
			t.Must(err, "Validate")
			errs := res.Msg.Diagnostics.GetErrors()
			if len(errs) == 0 || errs[0].Path != "/httpRoutes/0/hosts/1" {
				t.Errorf("an invalid host should fail at /httpRoutes/0/hosts/1, got %v", errs)
			}
		}},
		Scenario{Name: "router-rules", Description: "a router that declares rule actions accepts valid rules and points at invalid ones (core/router format)", Run: func(t *T) {
			c := ingressClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if len(caps.Msg.Capabilities.GetRuleActions()) == 0 {
				t.Skipf("no router rules")
			}
			good := ingressRoute("rules")
			good.RulesJson = `[{"id":"block-admin","when":{"field":"path","op":"prefix","value":"/admin"},"then":{"type":"block"}}]`
			res, err := c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{good}}}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("valid rules rejected at %q: %s", e.Path, e.Message)
			}
			bad := ingressRoute("rules")
			bad.RulesJson = `[{"id":"bad","when":{"field":"path","op":"regex","value":"(("},"then":{"type":"block"}}]`
			res, err = c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{bad}}}))
			t.Must(err, "Validate")
			if errs := res.Msg.Diagnostics.GetErrors(); len(errs) == 0 || errs[0].Path != "/httpRoutes/0/rulesJson" {
				t.Errorf("an invalid regular expression should fail at /httpRoutes/0/rulesJson, got %v", errs)
			}
		}},
		Scenario{Name: "router-gate", Description: "a router that runs the edge gate (D197) accepts rate_limit and challenge rules with a gate config, points at a malformed gate config, and declares both actions", Run: func(t *T) {
			c := ingressClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetGate() {
				t.Skipf("no edge gate")
			}
			for _, a := range []string{"rate_limit", "challenge"} {
				if !slices.Contains(caps.Msg.Capabilities.GetRuleActions(), a) {
					t.Errorf("a router with the gate must declare the %s action", a)
				}
			}
			good := ingressRoute("gate")
			good.RulesJson = `[{"id":"rl","then":{"type":"rate_limit","rate":100,"per":"minute","burst":20}},{"id":"ch","when":{"field":"path","op":"prefix","value":"/app"},"then":{"type":"challenge","mode":"auto"}}]`
			good.GateJson = `{"v":1,"resource":"res_gate","keys":[{"id":"k1","secret":"c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0LTEyMzQ="}],"reserved":"/.kild","core":"127.0.0.1:9","clearance":3600}`
			good.MaxBodyBytes = 1 << 20
			res, err := c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{good}}}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("valid gate route rejected at %q: %s", e.Path, e.Message)
			}
			bad := ingressRoute("gate")
			bad.GateJson = `{"v":1,`
			res, err = c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{bad}}}))
			t.Must(err, "Validate")
			if errs := res.Msg.Diagnostics.GetErrors(); len(errs) == 0 || errs[0].Path != "/httpRoutes/0/gateJson" {
				t.Errorf("a malformed gate config should fail at /httpRoutes/0/gateJson, got %v", errs)
			}
		}},
		Scenario{Name: "router-access", Description: "a router that runs access checks (D199) declares the edge gate too and accepts a route whose gate config carries an access policy and a share link's pass", Run: func(t *T) {
			c := ingressClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetAccess() {
				t.Skipf("no access checks")
			}
			if !caps.Msg.Capabilities.GetGate() {
				t.Errorf("access checks run in the edge gate: a router with access must declare gate")
			}
			gate := `{"v":1,"resource":"res_acc","keys":[{"id":"k1","secret":"c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0LTEyMzQ="}],"reserved":"/.kild","core":"127.0.0.1:9","checks":{"access":%s}}`
			policy := ingressRoute("access")
			policy.GateJson = fmt.Sprintf(gate, `{"scope":"res_acc","policy":"p1","maxAge":86400,"leeway":60,"bypass":["/healthz"],"addresses":["10.0.0.0/8"],"tokens":[{"id":"t1","name":"ci","hash":"`+strings.Repeat("a", 64)+`"}]}`)
			link := ingressRoute("access")
			link.Id, link.Hosts = "share:shr_conformance", []string{"share-conformance.example.com"}
			link.GateJson = fmt.Sprintf(gate, `{"scope":"share:shr_conformance","policy":"s1","open":true,"expires":4102444800}`)
			res, err := c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{policy, link}}}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("valid access route rejected at %q: %s", e.Path, e.Message)
			}
		}},
		Scenario{Name: "maintenance-team-bypass", Description: "a router that declares team bypass (D66) accepts a maintenance bypass secret and points at a malformed one", Run: func(t *T) {
			c := ingressClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetMaintenanceTeamBypass() {
				t.Skipf("no maintenance team bypass")
			}
			good := ingressRoute("team")
			good.Maintenance = &ingressv1.Maintenance{Active: true, BypassSecret: "Zm9yLXRoZS10ZWFtLW9ubHktMTIzNDU2", BypassCookieMaxAgeSeconds: 3600}
			res, err := c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{good}}}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("valid team bypass rejected at %q: %s", e.Path, e.Message)
			}
			bad := ingressRoute("team")
			bad.Maintenance = &ingressv1.Maintenance{Active: true, BypassSecret: `short"; Path=/`}
			res, err = c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{bad}}}))
			t.Must(err, "Validate")
			if errs := res.Msg.Diagnostics.GetErrors(); len(errs) == 0 || errs[0].Path != "/httpRoutes/0/maintenance/bypassSecret" {
				t.Errorf("a malformed secret should fail at /httpRoutes/0/maintenance/bypassSecret, got %v", errs)
			}
		}},
		Scenario{Name: "release-split", Description: "a router that declares weighted_backends (D196) accepts a release split between two deployments, points at one whose shares do not add up to 1000, and applies it", Run: func(t *T) {
			c := ingressClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetWeightedBackends() {
				t.Skipf("no weighted backends")
			}
			split := func(name string, permille uint32) *ingressv1.HttpRoute {
				rt := ingressRoute(name)
				rt.Endpoints = append(rt.Endpoints, &ingressv1.Endpoint{Address: "10.0.3.8:8080", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1, DeploymentId: "conf-dep-new", Replica: "0"})
				rt.Split = &ingressv1.Split{Groups: []*ingressv1.SplitGroup{{DeploymentId: "conf-dep", Permille: 1000 - permille}, {DeploymentId: "conf-dep-new", Permille: permille}}}
				if caps.Msg.Capabilities.GetSplitSticky() {
					rt.Split.Sticky = &ingressv1.SplitSticky{Cookie: "kild_release", MaxAgeS: 3600}
					rt.Split.Header = &ingressv1.SplitHeader{Name: "X-Kild-Preview", Value: "conformance-" + randID(), DeploymentId: "conf-dep-new"}
				}
				return rt
			}
			for _, p := range []uint32{0, 50, 1000} {
				good := split("split", p)
				res, err := c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{good}}}))
				t.Must(err, "Validate")
				for _, e := range res.Msg.Diagnostics.GetErrors() {
					t.Errorf("valid split at %d permille rejected at %q: %s", p, e.Path, e.Message)
				}
			}
			bad := split("split", 50)
			bad.Split.Groups[0].Permille = 900
			res, err := c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{bad}}}))
			t.Must(err, "Validate")
			if errs := res.Msg.Diagnostics.GetErrors(); len(errs) == 0 || errs[0].Path != "/httpRoutes/0/split/groups" {
				t.Errorf("shares adding up to 950 should fail at /httpRoutes/0/split/groups, got %v", errs)
			}
			rt := split("split-apply", 250)
			applied := ingressApply(t, rt)
			if st := ingressStatus(applied.Statuses, rt.Id); st == nil || st.State == ingressv1.RouteState_ROUTE_STATE_ERROR {
				t.Errorf("a split route did not apply: %v", st)
			}
		}},
		Scenario{Name: "release-split-sticky", Description: "a router that declares split_sticky also declares weighted_backends and refuses a malformed sticky cookie or tester header", Run: func(t *T) {
			c := ingressClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetSplitSticky() {
				t.Skipf("no sticky splits")
			}
			if !caps.Msg.Capabilities.GetWeightedBackends() {
				t.Errorf("split_sticky without weighted_backends")
			}
			for _, c2 := range []struct {
				path string
				mut  func(*ingressv1.Split)
			}{
				{"/httpRoutes/0/split/sticky/cookie", func(s *ingressv1.Split) { s.Sticky.Cookie = "bad;cookie" }},
				{"/httpRoutes/0/split/header/value", func(s *ingressv1.Split) { s.Header.Value = "has space" }},
				{"/httpRoutes/0/split/header/deploymentId", func(s *ingressv1.Split) { s.Header.DeploymentId = "conf-dep-none" }},
			} {
				rt := ingressRoute("sticky")
				rt.Split = &ingressv1.Split{Groups: []*ingressv1.SplitGroup{{DeploymentId: "conf-dep", Permille: 1000}},
					Sticky: &ingressv1.SplitSticky{Cookie: "kild_release"}, Header: &ingressv1.SplitHeader{Name: "X-Kild-Preview", Value: "conformance-value", DeploymentId: "conf-dep"}}
				c2.mut(rt.Split)
				res, err := c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{rt}}}))
				t.Must(err, "Validate")
				found := false
				for _, e := range res.Msg.Diagnostics.GetErrors() {
					found = found || e.Path == c2.path
				}
				if !found {
					t.Errorf("want an error at %s, got %v", c2.path, res.Msg.Diagnostics.GetErrors())
				}
			}
		}},
		Scenario{Name: "apply-status", Description: "ApplyRoutes returns the generation and a status per route; GetStatus agrees", Run: func(t *T) {
			rt := ingressRoute("apply")
			res := ingressApply(t, rt)
			if ingressStatus(res.Statuses, rt.Id) == nil {
				t.Errorf("no status for route %s", rt.Id)
			}
			st, err := ingressClient(t).GetStatus(t.Context(), connect.NewRequest(&ingressv1.GetStatusRequest{}))
			t.Must(err, "GetStatus")
			if st.Msg.AppliedGeneration != res.AppliedGeneration || ingressStatus(st.Msg.Statuses, rt.Id) == nil {
				t.Errorf("GetStatus disagrees with ApplyRoutes: %v", st.Msg)
			}
		}},
		Scenario{Name: "stale-generation", Description: "an older snapshot never replaces a newer one", Run: func(t *T) {
			newer := ingressRoute("newer")
			res := ingressApply(t, newer)
			older := ingressRoute("older")
			stale, err := ingressClient(t).ApplyRoutes(t.Context(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{
				Snapshot: &ingressv1.RouteSnapshot{Generation: res.AppliedGeneration - 1, HttpRoutes: []*ingressv1.HttpRoute{older}}}))
			t.Must(err, "ApplyRoutes (stale)")
			if stale.Msg.AppliedGeneration != res.AppliedGeneration || ingressStatus(stale.Msg.Statuses, newer.Id) == nil {
				t.Errorf("a stale snapshot replaced generation %d: %v", res.AppliedGeneration, stale.Msg)
			}
		}},
		Scenario{Name: "becomes-ready", Description: "a route with an active endpoint becomes ready with a public URL for its host", Run: func(t *T) {
			rt := ingressRoute("ready")
			ingressApply(t, rt)
			var st *ingressv1.RouteStatus
			t.Eventually(30*time.Second, "route never became ready", func() bool {
				res, err := ingressClient(t).GetStatus(t.Context(), connect.NewRequest(&ingressv1.GetStatusRequest{}))
				t.Must(err, "GetStatus")
				st = ingressStatus(res.Msg.Statuses, rt.Id)
				return st != nil && st.State == ingressv1.RouteState_ROUTE_STATE_READY
			})
			if !st.UpstreamHealthy {
				t.Errorf("route with an active endpoint reports an unhealthy upstream")
			}
			if len(st.PublicUrls) == 0 || !strings.Contains(st.PublicUrls[0], rt.Hosts[0]) {
				t.Errorf("public URLs %v do not name %s", st.PublicUrls, rt.Hosts[0])
			}
		}},
		Scenario{Name: "watch-status", Description: "WatchStatus sends the current status at once, including a newly applied route", Run: func(t *T) {
			rt := ingressRoute("watch")
			res := ingressApply(t, rt)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			stream, err := ingressClient(t).WatchStatus(ctx, connect.NewRequest(&ingressv1.WatchStatusRequest{}))
			t.Must(err, "WatchStatus")
			defer func() { _ = stream.Close() }()
			if !stream.Receive() {
				t.Fatalf("WatchStatus sent nothing: %v", stream.Err())
			}
			m := stream.Msg()
			if m.AppliedGeneration != res.AppliedGeneration || ingressStatus(m.Statuses, rt.Id) == nil {
				t.Errorf("first WatchStatus message is not the current status: %v", m)
			}
			if st := ingressStatus(m.Statuses, rt.Id); st != nil && len(st.Hosts) != len(rt.Hosts) {
				t.Errorf("want one host status per host (%d), got %v", len(rt.Hosts), st.Hosts)
			}
		}},
		Scenario{Name: "access-logs", Description: "AccessLogs streams entries in the fixed schema for routed requests", Run: func(t *T) {
			c := ingressClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetAccessLogs() {
				t.Skipf("no access logs")
			}
			rt := ingressRoute("logs")
			res := ingressApply(t, rt)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			// A real router logs real requests: send some to its public URLs on this host
			// (a simulated router logs on its own and these simply fail).
			if st := ingressStatus(res.Statuses, rt.Id); st != nil {
				go pokeLocal(ctx, st.PublicUrls)
			}
			stream, err := c.AccessLogs(ctx, connect.NewRequest(&ingressv1.AccessLogsRequest{Follow: true, RouteIds: []string{rt.Id}}))
			t.Must(err, "AccessLogs")
			defer func() { _ = stream.Close() }()
			for stream.Receive() {
				if es := stream.Msg().Entries; len(es) > 0 { // the first entry decides
					e := es[0]
					if e.RouteId != rt.Id {
						t.Fatalf("filtered by %s, got an entry for %s", rt.Id, e.RouteId)
					}
					if e.TimeMs == 0 || e.Status == 0 || e.Host == "" {
						t.Errorf("incomplete entry: %v", e)
					}
					return
				}
			}
			t.Errorf("no access-log entry within the timeout: %v", stream.Err())
		}},
		Scenario{Name: "l4-status", Description: "a router that proxies TCP reports a TCP port's status: listening (L4Status) with its live endpoints and a public URL naming the port", Run: func(t *T) {
			c := ingressClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetL4Tcp() {
				t.Skipf("no TCP proxies")
			}
			probe, err := net.Listen("tcp", "127.0.0.1:0") // a port free on this host now
			t.Must(err, "find a free port")
			port := uint32(probe.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port fits
			_ = probe.Close()
			rt := &ingressv1.L4Route{Id: "conf-l4-" + randID(), Protocol: "tcp", Port: port, ResourceId: "conf-res",
				Endpoints: []*ingressv1.Endpoint{{Address: "10.0.3.7:25565", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1, DeploymentId: "conf-dep", Replica: "0"}}}
			gen := ingressGen()
			res, err := c.ApplyRoutes(t.Context(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: gen, L4Routes: []*ingressv1.L4Route{rt}}}))
			t.Must(err, "ApplyRoutes")
			t.Cleanup(func() {
				_, _ = c.ApplyRoutes(t.Context(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: ingressGen()}}))
			})
			st := ingressStatus(res.Msg.Statuses, rt.Id)
			if st == nil {
				t.Fatalf("no status for L4 route %s", rt.Id)
			}
			if st.State == ingressv1.RouteState_ROUTE_STATE_ERROR {
				t.Fatalf("port %d is free, yet the route is ERROR: %s", port, st.Message)
			}
			if len(st.PublicUrls) == 0 || !strings.HasSuffix(st.PublicUrls[0], fmt.Sprintf(":%d", port)) {
				t.Errorf("public URLs %v do not name port %d", st.PublicUrls, port)
			}
			if st.L4 == nil {
				t.Skipf("the router does not report L4Status (optional)")
			}
			if !st.L4.Listening || len(st.L4.ListenAddresses) == 0 {
				t.Errorf("a READY L4 route must report listening with its addresses: %v", st.L4)
			}
			if st.L4.Endpoints != 1 {
				t.Errorf("L4Status.endpoints %d, want the one active endpoint", st.L4.Endpoints)
			}
		}},
		Scenario{Name: "l4-tls-terminate", Description: "a router that declares l4_tls_terminate (D317) applies a TCP route found by its server name, reports it, and points at one with a port", Run: func(t *T) {
			c := ingressClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetL4TlsTerminate() {
				t.Skipf("the router does not terminate TLS for TCP routes")
			}
			route := func(port uint32) *ingressv1.L4Route {
				return &ingressv1.L4Route{Id: "conf-sni", Protocol: "tcp", Port: port, ServerName: "conf-sni.localhost", TlsTerminate: true, ProxyProtocol: true,
					Endpoints: []*ingressv1.Endpoint{{Address: "127.0.0.1:1", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}}
			}
			v, err := c.Validate(t.Context(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{L4Routes: []*ingressv1.L4Route{route(6379)}}}))
			t.Must(err, "Validate")
			if len(v.Msg.GetDiagnostics().GetErrors()) == 0 {
				t.Errorf("a TLS-terminated route with its own port was accepted")
			}
			res, err := c.ApplyRoutes(t.Context(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: ingressGen(), L4Routes: []*ingressv1.L4Route{route(0)}}}))
			t.Must(err, "ApplyRoutes")
			t.Cleanup(func() {
				_, _ = c.ApplyRoutes(t.Context(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: ingressGen()}}))
			})
			st := ingressStatus(res.Msg.Statuses, "conf-sni")
			if st == nil || len(st.PublicUrls) != 1 || !strings.Contains(st.PublicUrls[0], "conf-sni.localhost") {
				t.Errorf("status %v, want one naming conf-sni.localhost", st)
			}
		}},
		Scenario{Name: "failover", Description: "a router that declares failover (D356) applies a route whose endpoints are on two machines with it, sticky and split ones too", Run: func(t *T) {
			caps, err := ingressClient(t).GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetFailover() {
				t.Skipf("the router does not fail over between machines")
			}
			var routes []*ingressv1.HttpRoute
			for _, name := range []string{"failover", "failover-sticky", "failover-weighted"} {
				rt := ingressRoute(name)
				rt.Sticky = name == "failover-sticky"
				rt.Failover = &ingressv1.Failover{DialTimeoutMs: 1000, UnackedTimeoutMs: 5000, DownMs: 10_000, TryMs: 10_000}
				rt.Endpoints = append(rt.Endpoints, &ingressv1.Endpoint{Address: "10.0.4.7:8080", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1, DeploymentId: "conf-dep", Replica: "1"})
				if name == "failover-weighted" {
					rt.Endpoints[1].Weight = 3
				}
				routes = append(routes, rt)
			}
			res := ingressApply(t, routes...)
			for _, rt := range routes {
				if st := ingressStatus(res.Statuses, rt.Id); st == nil || st.State == ingressv1.RouteState_ROUTE_STATE_ERROR || !st.UpstreamHealthy {
					t.Errorf("route %s with failover: %v", rt.Id, st)
				}
			}
		}},
		Scenario{Name: "export-certificates", Description: "a router that declares export_certificates (D356) hands out the certificate of a host it serves, once, with its key, and says nothing of a host that is not in its table; another router's table with that certificate makes the host ready", Run: func(t *T) {
			c := ingressClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetExportCertificates() {
				t.Skipf("the router does not export certificates")
			}
			rt := ingressRoute("export")
			rt.Hosts[0] = "export-" + strings.ToLower(randID()) + ".localhost" // no CA outside is asked
			ingressApply(t, rt)
			ask := func(hosts ...string) []*ingressv1.HostCertificate {
				res, err := c.ExportCertificates(t.Context(), connect.NewRequest(&ingressv1.ExportCertificatesRequest{Hosts: hosts}))
				t.Must(err, "ExportCertificates")
				return res.Msg.Certificates
			}
			var got []*ingressv1.HostCertificate
			for end := time.Now().Add(30 * time.Second); len(got) == 0 && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				got = ask(rt.Hosts[0], rt.Hosts[0], "elsewhere.conformance.example.com")
			}
			if len(got) != 1 {
				t.Fatalf("%d certificates for one host, want 1", len(got))
			}
			pair, err := tls.X509KeyPair([]byte(got[0].CertificatePem), []byte(got[0].PrivateKeyPem))
			if err != nil || pair.Leaf.VerifyHostname(rt.Hosts[0]) != nil || got[0].NotAfterMs != pair.Leaf.NotAfter.UnixMilli() || !slices.Contains(got[0].Hosts, rt.Hosts[0]) {
				t.Errorf("the exported chain and key are not a certificate for %s (hosts %v, key pair: %v)", rt.Hosts[0], got[0].Hosts, err)
			}
			if n := len(ask("elsewhere.conformance.example.com")); n != 0 {
				t.Errorf("%d certificates for a host that is not in the table", n)
			}
			// The same table as another machine gets it: first without the certificate, then with it.
			rt.Tls = &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_PROVIDED}
			for _, certs := range [][]*ingressv1.HostCertificate{nil, got} {
				res, err := c.ApplyRoutes(t.Context(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: ingressGen(),
					HttpRoutes: []*ingressv1.HttpRoute{rt}, ChallengeUpstream: "127.0.0.1:9", Certificates: certs}}))
				t.Must(err, "ApplyRoutes")
				if st := ingressStatus(res.Msg.Statuses, rt.Id); st == nil || st.CertificateReady != (certs != nil) || st.State == ingressv1.RouteState_ROUTE_STATE_ERROR {
					t.Errorf("with %d certificates sent: %v", len(certs), st)
				}
			}
		}},
		Scenario{Name: "survive-restart", Description: "the applied route table survives a component restart", Run: func(t *T) {
			rt := ingressRoute("restart")
			res := ingressApply(t, rt)
			t.Restart()
			st, err := ingressClient(t).GetStatus(t.Context(), connect.NewRequest(&ingressv1.GetStatusRequest{}))
			t.Must(err, "GetStatus")
			if st.Msg.AppliedGeneration != res.AppliedGeneration || ingressStatus(st.Msg.Statuses, rt.Id) == nil {
				t.Errorf("routes lost across the restart: generation %d, want %d", st.Msg.AppliedGeneration, res.AppliedGeneration)
			}
		}},
	)
}
