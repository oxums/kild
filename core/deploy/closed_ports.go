package deploy

import (
	"slices"

	"github.com/lu2000luk/kild/core/domain"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// A public TCP port can be closed while its number stays the service's: the
// routers don't listen on it, and the service's HTTP addresses (core/tcphttp),
// which take their endpoints from the same route, go on working.

// portSay is what a resource's deployments say of one public TCP port.
type portSay struct {
	closed  bool
	serving bool // a deployment that serves said so, not only one on its way out
}

// sayPorts adds what d says of its TCP ports. A deployment that serves
// decides over a draining one; between two that serve, closed wins.
func sayPorts(had map[int]portSay, d *domain.Deployment, snap *Snapshot) map[int]portSay {
	serving := d.State != domain.DeployDraining
	for _, dm := range specOf(snap.Resource).Config.Domains {
		if dm.Kind != "tcp" || dm.PublicPort == 0 {
			continue
		}
		if had == nil {
			had = map[int]portSay{}
		}
		switch old, ok := had[dm.PublicPort]; {
		case !ok || serving && !old.serving:
			had[dm.PublicPort] = portSay{dm.Closed, serving}
		case serving == old.serving:
			had[dm.PublicPort] = portSay{old.closed || dm.Closed, serving}
		}
	}
	return had
}

// closeRoutes takes the closed ports out of the tables the routers are about
// to get, and returns them with a status each, for the port's state.
func closeRoutes(tables map[string]*ingressv1.RouteSnapshot, meta map[string]RouteMeta) (map[string]routeInfo, []*ingressv1.RouteStatus) {
	shut := map[string]routeInfo{}
	var statuses []*ingressv1.RouteStatus
	for rid, t := range tables {
		t.L4Routes = slices.DeleteFunc(t.L4Routes, func(r *ingressv1.L4Route) bool {
			m := meta[r.ResourceId]
			if r.Protocol != "tcp" || r.ServerName != "" || !m.closed[int(r.Port)].closed {
				return false
			}
			in := routeInfo{resID: r.ResourceId, envID: m.EnvironmentID, kind: "tcp", port: int(r.Port), router: rid, proxyProto: r.ProxyProtocol, closed: true}
			for _, e := range r.Endpoints {
				in.upstreams = append(in.upstreams, e.Address)
			}
			shut[r.Id] = in
			statuses = append(statuses, &ingressv1.RouteStatus{RouteId: r.Id, State: ingressv1.RouteState_ROUTE_STATE_READY, UpstreamHealthy: len(in.upstreams) > 0})
			return true
		})
	}
	return shut, statuses
}
