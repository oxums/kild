package conformance

import (
	"context"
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
		Scenario{Name: "access-logs", Description: "AccessLogs streams entries in the fixed schema for routed requests", Run: func(t *T) {
			c := ingressClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetAccessLogs() {
				t.Skipf("no access logs")
			}
			rt := ingressRoute("logs")
			ingressApply(t, rt)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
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
