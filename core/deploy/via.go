package deploy

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Ports through another server (D436). A public TCP or UDP port opens on the
// server, and on the nodes that accept public traffic. With `via` in its entry
// of config.domains it opens on one other server only, which sends the traffic
// over the network between nodes to where the service runs. It is read from the
// environment's newest revision, as router rules are, so changing it restarts
// nothing. That server gets the routes of its ports and nothing else
// (router.PortsTable), and no other machine listens on them.

// Carrier is a server that ports go through, as core/api describes it to
// everybody who may see one of the services.
type Carrier struct {
	Name    string // as people know it, also when it was removed
	Address string // what people connect to: a name or an IP address; "": not known
	Why     string // why it carries nothing now, with the fix; "": it does
	Trouble string // why its router does not do as it is told, for a port that does not open
}

// openedBy is the command that opens a port on the server it is given. People paste it,
// and whoever may name a service must not have another command run that way.
func (in routeInfo) openedBy() string {
	name := in.name
	if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_@%+=:,./-") != "" {
		name = "'" + strings.ReplaceAll(name, "'", `'\''`) + "'"
	}
	return fmt.Sprintf("kild ports via %s %d/%s", name, in.port, in.kind)
}

// carrierHost is where people reach the ports that a server carries, "" while nobody knows.
func (e *Engine) carrierHost(node string) string {
	if e.routers == nil {
		return ""
	}
	return e.routers.Carrier(node).Address
}

// viaPorts adds which server carries a resource's public ports, "" for this
// one, by L4 route id.
func viaPorts(to map[string]string, r *domain.Resource, resID string) map[string]string {
	for _, dm := range specOf(r).Config.Domains {
		if dm.Kind != "tcp" && dm.Kind != "udp" || dm.PublicPort == 0 {
			continue
		}
		if to == nil {
			to = map[string]string{}
		}
		if dm.Via == placement.Server {
			dm.Via = ""
		}
		to[l4ID(resID, dm.Kind, dm.PublicPort)] = dm.Via
	}
	return to
}

// splitPorts takes the ports that go through another server out of the tables the
// routers are about to get, and returns them by node. It reads the newest
// revision of the environments with a public port, in one query. Callers hold
// routes.mu.
func (e *Engine) splitPorts(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]RouteMeta) (map[string][]*ingressv1.L4Route, map[string]routeInfo, error) {
	port := func(r *ingressv1.L4Route) bool { // not the address of a key-value store
		return r.ServerName == "" && meta[r.ResourceId].EnvironmentID != ""
	}
	envs := map[string]bool{}
	for _, t := range tables {
		for _, r := range t.L4Routes {
			if port(r) {
				envs[meta[r.ResourceId].EnvironmentID] = true
			}
		}
	}
	nr := &e.nodeRoutes
	if len(envs) == 0 {
		nr.vias = nil
		return nil, nil, nil
	}
	heads, err := e.st.HeadDocuments(ctx, slices.Sorted(maps.Keys(envs)))
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, err
		}
		e.log.Warn("reading which server each public port opens on (they stay where they are)", "err", err) // and every website gets its routes
	}
	said := map[string]map[string]string{} // resource id → what its newest settings say
	vias := map[string]string{}
	ports, infos := map[string][]*ingressv1.L4Route{}, map[string]routeInfo{}
	for _, t := range tables {
		t.L4Routes = slices.DeleteFunc(t.L4Routes, func(r *ingressv1.L4Route) bool {
			if !port(r) {
				return false
			}
			m := meta[r.ResourceId]
			if said[r.ResourceId] == nil {
				said[r.ResourceId] = map[string]string{}
				if rev := heads[m.EnvironmentID]; rev != nil && rev.Document != nil {
					viaPorts(said[r.ResourceId], rev.Document.Resources[r.ResourceId], r.ResourceId)
				}
			}
			via, ok := said[r.ResourceId][r.Id]
			if !ok { // out of the settings, while a deployment that had it still serves: it stays where it was open
				if via, ok = nr.vias[r.Id]; !ok {
					via = m.vias[r.Id]
				}
			}
			vias[r.Id] = via
			if via == "" {
				return false
			}
			if i := slices.IndexFunc(ports[via], func(o *ingressv1.L4Route) bool { return o.Id == r.Id }); i >= 0 { // on its way from one router to another
				r.Endpoints = append(r.Endpoints, ports[via][i].Endpoints...)
				ports[via][i] = r
			} else {
				ports[via] = append(ports[via], r)
			}
			in := l4Info(AgentID(via, RouterInstance), r, m)
			in.via, in.asleep = via, m.Sleeping
			in.onlyHere = len(r.Endpoints) > 0 && !slices.ContainsFunc(r.Endpoints, func(ep *ingressv1.Endpoint) bool { return !router.Loopback(ep.Address) })
			infos[r.Id] = in
			return true
		})
	}
	nr.vias = vias
	return ports, infos, nil
}

// nameCarriers says of the ports in infos what people see of their servers.
func (e *Engine) nameCarriers(infos map[string]routeInfo) {
	known := map[string]Carrier{}
	for id, in := range infos {
		c, ok := known[in.via]
		if !ok {
			c = Carrier{Name: "another server", Why: "This Kild runs without other servers, so nothing carries this port and nobody can connect."}
			if e.routers != nil {
				c = e.routers.Carrier(in.via)
			}
			known[in.via] = c
		}
		in.viaName, in.host, in.out, in.trouble = c.Name, c.Address, c.Why, c.Trouble
		infos[id] = in
	}
}

// carriedStatuses is what the servers said last of the ports they carry, one
// status per port. A port nobody said anything of yet is about to open.
func (e *Engine) carriedStatuses(infos map[string]routeInfo) []*ingressv1.RouteStatus {
	nr := &e.nodeRoutes
	nr.mu.Lock()
	defer nr.mu.Unlock()
	var out []*ingressv1.RouteStatus
	for id, in := range infos {
		st := nr.said[in.via][id]
		if st == nil {
			in.opening = true
			infos[id] = in
			st = &ingressv1.RouteStatus{RouteId: id, State: ingressv1.RouteState_ROUTE_STATE_PENDING}
		} else if st.State == ingressv1.RouteState_ROUTE_STATE_ERROR && in.out == "" {
			st = proto.CloneOf(st)
			st.Message = fmt.Sprintf("%s cannot open %s port %d for this service. Its router says: %s", in.viaName, strings.ToUpper(in.kind), in.port, st.Message)
		} else if in.out != "" {
			st = &ingressv1.RouteStatus{RouteId: id, State: ingressv1.RouteState_ROUTE_STATE_PENDING} // what it said before is no news of now
		}
		out = append(out, st)
	}
	return out
}

// hear keeps what a node's router says of the ports it carries, in words that
// are safe to show: the machine is not this one. It reports whether a port
// changed, not only its counters.
func (nr *nodeRoutes) hear(node string, ports []*ingressv1.L4Route, statuses []*ingressv1.RouteStatus) (changed bool) {
	if len(ports) == 0 {
		delete(nr.said, node)
		return false
	}
	now := map[string]*ingressv1.RouteStatus{}
	for _, st := range statuses {
		if !slices.ContainsFunc(ports, func(r *ingressv1.L4Route) bool { return r.Id == st.RouteId }) {
			continue
		}
		c := &ingressv1.RouteStatus{RouteId: st.RouteId, State: st.State, Message: nodes.Clean(st.Message, 600), UpstreamHealthy: st.UpstreamHealthy}
		if l := st.L4; l != nil {
			c.L4 = &ingressv1.L4Status{Listening: l.Listening, Endpoints: l.Endpoints, Connections: l.Connections, Active: l.Active, Refused: l.Refused, DialFailures: l.DialFailures,
				LastDialOkMs: l.LastDialOkMs, LastDialErrorMs: l.LastDialErrorMs, LastDialError: nodes.Clean(l.LastDialError, 300), LastDialErrorEndpoint: nodes.Clean(l.LastDialErrorEndpoint, 100)}
			for i, a := range l.ListenAddresses {
				if i < 4 { // IPv4 and IPv6
					c.L4.ListenAddresses = append(c.L4.ListenAddresses, nodes.Clean(a, 60))
				}
			}
		}
		old := nr.said[node][st.RouteId]
		changed = changed || old == nil || old.State != c.State || old.Message != c.Message || (old.L4.GetLastDialErrorMs() > old.L4.GetLastDialOkMs()) != (c.L4.GetLastDialErrorMs() > c.L4.GetLastDialOkMs())
		now[st.RouteId] = c
	}
	if nr.said == nil {
		nr.said = map[string]map[string]*ingressv1.RouteStatus{}
	}
	nr.said[node] = now
	return changed
}

// carriedEnvs are the environments whose network a node has to reach for its ports.
func carriedEnvs(ports []*ingressv1.L4Route, meta map[string]RouteMeta) []string {
	envs := map[string]bool{}
	for _, r := range ports {
		envs[meta[r.ResourceId].EnvironmentID] = true
	}
	return slices.Sorted(maps.Keys(envs))
}

// CarriedPorts is what each node carries, from the last route sync.
func (e *Engine) CarriedPorts() map[string][]nodes.CarriedPort {
	nr := &e.nodeRoutes
	nr.mu.Lock()
	out := map[string][]nodes.CarriedPort{}
	for node, list := range nr.carried {
		out[node] = slices.Clone(list)
	}
	nr.mu.Unlock()
	e.routes.statusMu.Lock()
	defer e.routes.statusMu.Unlock()
	for _, list := range out {
		for i, c := range list {
			for _, p := range e.routes.ports[c.ResourceID] {
				if p.Kind == c.Kind && p.Port == c.Port {
					list[i].State = p.State
				}
			}
		}
	}
	return out
}

func (nr *nodeRoutes) note(ports map[string][]*ingressv1.L4Route, meta map[string]RouteMeta) {
	carried := map[string][]nodes.CarriedPort{}
	for node, list := range ports {
		for _, r := range list {
			m := meta[r.ResourceId]
			carried[node] = append(carried[node], nodes.CarriedPort{Kind: r.Protocol, Port: int(r.Port), ResourceID: r.ResourceId, Name: m.Name, ProjectID: m.ProjectID, EnvironmentID: m.EnvironmentID})
		}
		slices.SortFunc(carried[node], func(a, b nodes.CarriedPort) int { return cmp.Or(a.Port-b.Port, strings.Compare(a.Kind, b.Kind)) })
	}
	nr.mu.Lock()
	nr.carried = carried
	nr.mu.Unlock()
}
