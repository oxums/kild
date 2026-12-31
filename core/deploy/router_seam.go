package deploy

import (
	"context"

	"github.com/lu2000luk/kild/core/domain"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// RouteMeta says where an HTTP route's resource lives.
type RouteMeta struct {
	ProjectID, EnvironmentID, ResourceID, Name string
	// Pending is the state of the resource's deployment on its way (queued,
	// waiting, building or deploying; the furthest along), "" when none.
	Pending domain.DeploymentState
	// Failed: nothing serves or is on its way and its newest deployment failed.
	Failed bool
	// Crashed: as Failed, but the newest deployment crashed (exited while
	// starting, or its restarts gave up).
	Crashed bool
	// Paused: the resource's deployment is paused (D128): no endpoints, the Paused page.
	Paused bool
	// Sleeping: a deployment of the resource is asleep (its UDP ports have no endpoint, D98).
	Sleeping bool
	// PortHosts are the names people connect to its public TCP and UDP ports by, by L4 route id (portnames.go).
	PortHosts map[string]string

	closed map[int]portSay   // its public TCP ports, by number (closeRoutes)
	vias   map[string]string // its public ports, by L4 route id → the server its deployment was made with (via.go)
}

// DecorateRoutes, when set, adds router rules, custom pages, maintenance and
// uploaded certificates to the computed route tables (core/router/edge). meta
// and ups are keyed by resource id; ups holds every HTTP service's endpoints,
// public or not, for rules that route to another service.
var DecorateRoutes func(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]RouteMeta, ups map[string][]*ingressv1.Endpoint)

// RoutesSyncing, when set, hears of every route table the routers are about to
// get (core/tcphttp). DecorateRoutes also runs for tables only looked at.
var RoutesSyncing func(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]RouteMeta)

// DNSRoutes, when set, gives routes whose hosts need it the DNS-01
// challenge through a connected DNS provider (core/dns, D201): wildcard
// custom domains, automatic domains, proxied records.
var DNSRoutes func(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot)

// SandboxRoutes, when set, adds sandboxes' exposed ports (core/sandbox
// ports.go, D119) to the computed route tables, after the services' routes:
// a host a service routes stays the service's.
var SandboxRoutes func(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot)

// CompatRoutes, when set, adds the public addresses of key-value stores'
// connection strings (core/compat, D317) after the sandboxes' routes.
var CompatRoutes func(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]RouteMeta)

// CompatBroken, when set, says why a connection string that is on has no
// values now ("" when it has, or is off): the deployment fails with it.
var CompatBroken func(projectID, envID, resID string, r *domain.Resource) string

// ResyncRoutes sends every router its table again soon (rules, maintenance or
// a certificate changed).
func (e *Engine) ResyncRoutes() { e.routes.request() }

func resourceName(r *domain.Resource) string {
	if r == nil {
		return ""
	}
	return r.Name
}
