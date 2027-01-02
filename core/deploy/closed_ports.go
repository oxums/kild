package deploy

import (
	"slices"

	"github.com/oxums/kild/core/domain"
	ingressv1 "github.com/oxums/kild/gen/kild/ingress/v1"
)

// A public TCP or UDP port can be closed while its number stays the service's: the
// routers don't listen on it, and the service's HTTP addresses (core/tcphttp),
// which take their endpoints from the same route, go on working.

type portID struct {
	kind string // tcp, udp
	port int
}

// portSay is what a resource's deployments say of one public port.
type portSay struct {
	closed  bool
	serving bool // a deployment that serves said so, not only one on its way out
}

// sayPorts adds what d says of its TCP and UDP ports. A deployment that serves
// decides over a draining one; between two that serve, closed wins.
func sayPorts(had map[portID]portSay, d *domain.Deployment, snap *Snapshot) map[portID]portSay {
	serving := d.State != domain.DeployDraining
	for _, dm := range specOf(snap.Resource).Config.Domains {
		if dm.Kind != "tcp" && dm.Kind != "udp" || dm.PublicPort == 0 {
			continue
		}
		if had == nil {
			had = map[portID]portSay{}
		}
		k := portID{dm.Kind, dm.PublicPort}
		switch old, ok := had[k]; {
		case !ok || serving && !old.serving:
			had[k] = portSay{dm.Closed, serving}
		case serving == old.serving:
			had[k] = portSay{old.closed || dm.Closed, serving}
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
			if r.ServerName != "" || !m.closed[portID{r.Protocol, int(r.Port)}].closed {
				return false
			}
			in := l4Info(rid, r, m)
			in.closed = true
			shut[r.Id] = in
			statuses = append(statuses, &ingressv1.RouteStatus{RouteId: r.Id, State: ingressv1.RouteState_ROUTE_STATE_READY, UpstreamHealthy: len(in.upstreams) > 0})
			return true
		})
	}
	return shut, statuses
}
