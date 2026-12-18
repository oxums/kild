package deploy

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// TestFunctionRoutes: an isolate function's domains go to the function
// gateway on one route (no port), naming the function in a header; a pending
// one keeps the route without endpoints (the building page); tunnel domains
// get their own TLS-off route; a process-tier function routes like a service.
func TestFunctionRoutes(t *testing.T) {
	isoPrev, depPrev, epPrev := IsolateFunction, DeployIsolate, FunctionEndpoint
	t.Cleanup(func() { IsolateFunction, DeployIsolate, FunctionEndpoint = isoPrev, depPrev, epPrev })
	IsolateFunction = func(*domain.Resource) bool { return true }
	DeployIsolate = func(context.Context, *domain.Deployment, *domain.Resource, map[string]string) (string, error) {
		return "", nil
	}
	FunctionEndpoint = func(*domain.Deployment) string { return "127.0.0.1:4100" }

	spec := `{"config":{"domains":[{"kind":"generated","host":"hello-ab12.kild.localhost","targetPort":3000},{"kind":"custom","host":"api.example.com"},` +
		`{"kind":"tunnel","host":"Hello.example.net","exposure":"cf-1"},{"kind":"tcp","host":"tcp.kild.localhost","port":5432,"publicPort":20000}]}}`
	e := &Engine{cfg: config.NewResolver(nil, nil)}
	route := func(state domain.DeploymentState, name string, port int) *ingressv1.RouteSnapshot {
		t.Helper()
		snap := &Snapshot{Resource: &domain.Resource{Kind: domain.KindFunction, Name: name, Spec: json.RawMessage(spec)}, Port: port}
		d := &domain.Deployment{ID: "dep_1", ResourceID: "res_fn", EnvironmentID: "env_1", State: state}
		tab, ups := &ingressv1.RouteSnapshot{}, map[string][]*ingressv1.Endpoint{}
		e.addRoutes(tab, d, snap, nil, map[activator.Key]bool{}, ups)
		return tab
	}
	byID := func(tab *ingressv1.RouteSnapshot, id string) *ingressv1.HttpRoute {
		for _, r := range tab.HttpRoutes {
			if r.Id == id {
				return r
			}
		}
		t.Fatalf("no route %s in %v", id, tab.HttpRoutes)
		return nil
	}

	tab := route(domain.DeployActive, "hello", 0)
	if len(tab.HttpRoutes) != 2 || len(tab.L4Routes) != 0 {
		t.Fatalf("routes %v / %v: want one web route, one tunnel route and no TCP proxy", tab.HttpRoutes, tab.L4Routes)
	}
	web := byID(tab, "res_fn:fn")
	if !slices.Equal(web.Hosts, []string{"hello-ab12.kild.localhost", "api.example.com"}) || web.DnsTarget != "hello-ab12.kild.localhost" ||
		web.RequestHeaders[FunctionHeader] != "env_1/res_fn" || web.Websockets || web.GetTls().GetMode() == ingressv1.TlsMode_TLS_MODE_OFF {
		t.Errorf("web route %v", web)
	}
	if len(web.Endpoints) != 1 || web.Endpoints[0].Address != "127.0.0.1:4100" || web.Endpoints[0].State != ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE || web.Endpoints[0].DeploymentId != "dep_1" {
		t.Errorf("web endpoints %v: want the gateway", web.Endpoints)
	}
	tun := byID(tab, "res_fn:fn:x:cf-1")
	if !slices.Equal(tun.Hosts, []string{"hello.example.net"}) || tun.Exposure != "cf-1" || tun.GetTls().GetMode() != ingressv1.TlsMode_TLS_MODE_OFF ||
		tun.RequestHeaders[FunctionHeader] != "env_1/res_fn" || len(tun.Endpoints) != 1 {
		t.Errorf("tunnel route %v", tun)
	}
	if got := FunctionHosts(&Snapshot{Resource: &domain.Resource{Spec: json.RawMessage(spec)}}); !slices.Equal(got, []string{"hello-ab12.kild.localhost", "api.example.com", "hello.example.net"}) {
		t.Errorf("FunctionHosts %v", got)
	}

	if w := byID(route(domain.DeployBuilding, "hello", 0), "res_fn:fn"); len(w.Endpoints) != 0 {
		t.Errorf("pending function endpoints %v: want none, for the building page", w.Endpoints)
	}

	// Process tier: a container with a PORT, routed like a service.
	IsolateFunction = func(*domain.Resource) bool { return false }
	tab = route(domain.DeployBuilding, "process", 8080)
	if r := byID(tab, "res_fn:3000"); !slices.Equal(r.Hosts, []string{"hello-ab12.kild.localhost"}) || r.RequestHeaders[FunctionHeader] != "" {
		t.Errorf("process-tier route %v", r)
	}
	byID(tab, "res_fn:8080")
}
