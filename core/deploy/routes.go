package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/oxums/kild/core/activator"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	ingressv1 "github.com/oxums/kild/gen/kild/ingress/v1"
	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
)

// Routes are level-triggered: every sync recomputes each router's whole
// snapshot from the database (serving and draining deployments) and the
// network's attachments (their addresses), and sends it with a newer
// generation. A sync after a crash, a lost update or a router restart
// therefore converges by itself, and the periodic resync repairs drift.

var (
	setRoutesResync = config.NewDuration("deploy.routes.resync_interval", 30*time.Second,
		config.Desc("Route resync interval", "How often every router gets its full route table again, to repair drift (a router that restarted, a lost update)."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced())
	setRouteTimeout = config.NewDuration("deploy.routes.timeout_ms", 0,
		config.Desc("Upstream timeout", "Request timeout routers apply to services. 0: the router's default."), config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced())
)

// pendingRank orders the states of a deployment on its way (0: not on its way).
var pendingRank = map[domain.DeploymentState]int{domain.DeployQueued: 1, domain.DeployWaiting: 2, domain.DeployBuilding: 3, domain.DeployDeploying: 4}

type routeSync struct {
	mu   sync.Mutex // one sync at a time
	gen  uint64
	kick chan struct{}

	statusMu sync.Mutex              // guards errors for readers outside a sync
	errors   map[string][]RouteError // resource id → what its routers can't serve (route_status.go)
	ports    map[string][]RoutePort  // resource id → its public TCP/UDP ports' states (route_status.go)
	errEnv   map[string]string       // resource id → its environment, for clearing events
}

func (r *routeSync) request() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

func (e *Engine) routeLoop(ctx context.Context) {
	t := time.NewTicker(setRoutesResync.Get(e.cfg, config.Instance))
	defer t.Stop()
	e.routes.request()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-e.routes.kick:
		}
		if err := e.syncRoutes(ctx, ""); err != nil && ctx.Err() == nil {
			e.log.Warn("sync routes", "err", err)
		}
		t.Reset(setRoutesResync.Get(e.cfg, config.Instance))
	}
}

// RouteTables computes every router's route table (for tests and diagnostics).
func (e *Engine) RouteTables(ctx context.Context) (map[string]*ingressv1.RouteSnapshot, error) {
	tables, _, _, err := e.routeTables(ctx)
	return tables, err
}

// routeTables is RouteTables with where each routed resource lives, and the
// activator's targets the tables name.
func (e *Engine) routeTables(ctx context.Context) (map[string]*ingressv1.RouteSnapshot, map[string]RouteMeta, map[activator.Key]bool, error) {
	routers, err := e.comps.Instances(ctx, KindIngress)
	if err != nil {
		return nil, nil, nil, err
	}
	tables := map[string]*ingressv1.RouteSnapshot{}
	exposures := map[string]bool{} // enabled exposures (D88, exposures.go)
	for _, r := range routers {
		if r.Enabled {
			tables[r.ID] = &ingressv1.RouteSnapshot{} // also routers left with no routes: they must drop the old ones
			exposures[r.ID] = IsExposure(r)
		}
	}
	var deps []*domain.Deployment
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployActive, domain.DeployDraining, domain.DeploySleeping, domain.DeployPaused,
			domain.DeployQueued, domain.DeployWaiting, domain.DeployBuilding, domain.DeployDeploying}}, page)
		if err != nil {
			return nil, nil, nil, err
		}
		deps = append(deps, list.Items...)
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	// Deployments on their way (the building page): per resource, the one
	// furthest along. They give routes only to resources nothing serves.
	pending := map[string]*domain.Deployment{}
	deps = slices.DeleteFunc(deps, func(d *domain.Deployment) bool {
		if unrouted(d) {
			return true // only its workflow runs reach it (hold.go)
		}
		r := pendingRank[d.State]
		if r == 0 || d.State == domain.DeployDeploying && len(e.liveOf(d.ID)) > 0 { // or it has taken over some nodes (place_nodes.go)
			return false
		}
		if p := pending[d.ResourceID]; p == nil || r > pendingRank[p.State] {
			pending[d.ResourceID] = d
		}
		return true
	})
	// Who serves comes first and makes the routes of its service, also when a
	// newer version is on its way out (a release that was taken back). The
	// others stand behind it (putRoutes). Newest first within each.
	slices.SortStableFunc(deps, func(a, b *domain.Deployment) int { return leadRank(a) - leadRank(b) })
	leads := map[string]string{}              // resource id and router → the newest version of it that serves there
	addrs := map[string]map[string]string{}   // network instance → workload id → ipv4
	activators := map[activator.Key]bool{}    // sleeping deployments' targets in use
	meta := map[string]RouteMeta{}            // resource id → where it lives (router rules, router_seam.go)
	ups := map[string][]*ingressv1.Endpoint{} // resource id → HTTP endpoints, public or not (route rules' targets)
	closed := map[string]map[int]portSay{}    // resource id → its TCP ports, closed or not (closed_ports.go)
	fnIDs := map[string][2]string{}           // isolate function or static site resource id → its header and value (function_seam.go)
	hosts := map[string]string{}              // environment and hostname → the service that is called so (replicas.go)
	called := func(d *domain.Deployment, snap *Snapshot) {
		if snap.Hostname != "" {
			hosts[inEnv(d.EnvironmentID, snap.Hostname)] = d.ResourceID
		}
	}
	for _, d := range deps {
		snap := ReadSnapshot(d)
		called(d, &snap)
		rid := snap.Bindings[KindIngress]
		if rid == "" || specOf(snap.Resource).Config.CronSchedule != "" {
			continue
		}
		if tables[rid] == nil {
			tables[rid] = &ingressv1.RouteSnapshot{}
		}
		nid := snap.Bindings[KindNetwork]
		if _, ok := addrs[nid]; !ok && nid != "" {
			if addrs[nid], err = e.attachments(ctx, nid); err != nil {
				return nil, nil, nil, err
			}
		}
		at := d.ResourceID + " " + rid // a service that changes its router keeps its routes on the old one for the overlap
		if leads[at] == "" && leadRank(d) == 0 {
			leads[at] = d.ID
		}
		e.addRoutes(tables[rid], d, &snap, addrs[nid], activators, ups, leads[at] != "" && leadRank(d) > 0)
		if _, ok := fnIDs[d.ResourceID]; isolate(&snap) && !ok { // the first one leads; a container beside it does not mind the header
			hn, hv := routeHeader(&snap, d)
			fnIDs[d.ResourceID] = [2]string{hn, hv}
		}
		closed[d.ResourceID] = sayPorts(closed[d.ResourceID], d, &snap)
		meta[d.ResourceID] = RouteMeta{ProjectID: snap.ProjectID, EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, Name: resourceName(snap.Resource), closed: closed[d.ResourceID],
			Sleeping: d.State == domain.DeploySleeping || meta[d.ResourceID].Sleeping, Paused: d.State == domain.DeployPaused || meta[d.ResourceID].Paused,
			PortHosts: e.portHosts(&snap, d.ResourceID, d.EnvironmentID, meta[d.ResourceID].PortHosts), vias: viaPorts(meta[d.ResourceID].vias, snap.Resource, d.ResourceID)}
	}
	for rid, d := range pending {
		if m, ok := meta[rid]; ok { // something serves (or should: its replicas may be down)
			m.Pending = d.State
			meta[rid] = m
			continue
		}
		snap := ReadSnapshot(d)
		called(d, &snap)
		ing := snap.Bindings[KindIngress]
		if ing == "" || specOf(snap.Resource).Config.CronSchedule != "" {
			continue
		}
		if tables[ing] == nil {
			tables[ing] = &ingressv1.RouteSnapshot{}
		}
		e.addRoutes(tables[ing], d, &snap, nil, activators, ups, false) // routes without endpoints
		meta[rid] = RouteMeta{ProjectID: snap.ProjectID, EnvironmentID: d.EnvironmentID, ResourceID: rid, Name: resourceName(snap.Resource), Pending: d.State,
			PortHosts: e.portHosts(&snap, rid, d.EnvironmentID, nil)}
	}
	// Services whose newest deployment failed or crashed and that nothing
	// serves: a route without endpoints, for the deploy failed or crashed page
	// (D86) instead of the router's "nothing is published here" (and, without
	// a route, no certificate: a TLS alert). Deleted services are left out
	// (one head revision per environment).
	// shortcut: scans the failed deployments each sync (no index on state for finished rows); add a partial index if syncs get slow.
	heads := map[string]*domain.Document{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployFailed, domain.DeployCrashed}, Latest: true}, page)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, d := range list.Items {
			if _, ok := meta[d.ResourceID]; ok {
				continue
			}
			doc, ok := heads[d.EnvironmentID]
			if !ok {
				if rev, err := e.st.GetRevision(ctx, d.EnvironmentID, 0); err == nil {
					doc = rev.Document
				}
				heads[d.EnvironmentID] = doc
			}
			if doc == nil || doc.Resources[d.ResourceID] == nil {
				continue
			}
			snap := ReadSnapshot(d)
			called(d, &snap)
			ing := snap.Bindings[KindIngress]
			if ing == "" || specOf(snap.Resource).Config.CronSchedule != "" {
				continue
			}
			if tables[ing] == nil {
				tables[ing] = &ingressv1.RouteSnapshot{}
			}
			e.addRoutes(tables[ing], d, &snap, nil, activators, ups, false)
			meta[d.ResourceID] = RouteMeta{ProjectID: snap.ProjectID, EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, Name: resourceName(snap.Resource), Failed: true,
				Crashed: d.State == domain.DeployCrashed, PortHosts: e.portHosts(&snap, d.ResourceID, d.EnvironmentID, nil)}
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	e.noteHosts(hosts)
	live := e.applySplits(ctx, tables) // blue-green and canary releases (release_drive.go, D196)
	yieldRoutes(tables, deps, leads, live)
	if DecorateRoutes != nil { // seam: router rules, pages, maintenance, uploaded certificates (core/router/edge)
		DecorateRoutes(ctx, tables, meta, ups)
	}
	if DNSRoutes != nil { // seam: DNS-01 through a connected DNS provider (core/dns)
		DNSRoutes(ctx, tables)
	}
	if SandboxRoutes != nil { // seam: sandboxes' exposed ports (core/sandbox)
		SandboxRoutes(ctx, tables)
	}
	if CompatRoutes != nil { // seam: public Redis addresses of key-value stores (core/compat)
		CompatRoutes(ctx, tables, meta)
	}
	claimRoutes(tables, exposures, e.claims(ctx, routers)) // hosts under an exposure's base go through it (D126, publish.go)
	e.addSelfRoutes(ctx, tables, exposures, meta)          // Kild's own dashboard through an exposure (self.go, D138)
	e.guardExposureRoutes(tables, exposures)               // exposure routes answer only the exposure (net.publish.exposure_only)
	e.functionRuleTargets(tables, fnIDs)                   // rules that route to an isolate function name it (function_seam.go)
	exposeRoutes(tables, exposures)                        // tunnel domains: the exposure gets its routes, decorated as on the router
	nameRawPorts(tables, exposures, meta)                  // names that are no websites, for the exposures' own page (portnames.go)
	e.tokenExposures(tables, exposures)                    // each exposure's token for the router (D140, publish.go)
	e.idleForwards(setForwardIdle.Get(e.cfg, config.Instance))
	for _, t := range tables {
		sort.Slice(t.HttpRoutes, func(i, j int) bool { return t.HttpRoutes[i].Id < t.HttpRoutes[j].Id })
		sort.Slice(t.L4Routes, func(i, j int) bool { return t.L4Routes[i].Id < t.L4Routes[j].Id })
	}
	return tables, meta, activators, nil
}

func (e *Engine) attachments(ctx context.Context, nid string) (map[string]string, error) {
	n, err := e.comps.Network(nid)
	if err != nil {
		return nil, err
	}
	f, away := n.(*fleetNetworks)
	if away {
		n = f.NetworkServiceClient // only the server's own is asked
	}
	res, err := n.ListAttachments(ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
	if err != nil {
		return nil, fmt.Errorf("network %s: %w", nid, err)
	}
	out := map[string]string{}
	for _, a := range res.Msg.Attachments {
		out[a.WorkloadId] = a.Ipv4
	}
	if away { // where the others are is known (core/mesh): a machine that is slow must not hold up every route
		for _, r := range e.fleet.Book.All() {
			if r.Node == "" {
				delete(out, r.Workload)
			} else if node := nodeID(r.Node); node != "" {
				out[r.Workload] = e.fleet.Where(node, r.Workload)
			}
		}
	}
	return out, nil
}

// leadRank orders the versions of a service by their say in its routes: who
// serves, who still serves during its overlap, who stops.
func leadRank(d *domain.Deployment) int {
	switch {
	case d.State != domain.DeployDraining:
		return 0
	case d.Step == stepOverlap:
		return 1
	}
	return 2
}

// putRoutes adds the HTTP routes of one version of a service to t. It joins the
// routes its service has already, by host: a visitor asks for a name, and each
// version answers it on the port it has for it, which may be another one. Where
// those ports differ among the hosts of one route, the route is split. Hosts that
// are left get routes of their own, but not those of a version behind one that
// serves: two routes with one host are two answers, and the router either picks
// the old one or refuses the whole table (nginx: duplicate location).
func putRoutes(t *ingressv1.RouteSnapshot, own []*ingressv1.HttpRoute, behind bool) {
	shares := func(a, b *ingressv1.HttpRoute) bool {
		return a.ResourceId == b.ResourceId && a.Exposure == b.Exposure && slices.ContainsFunc(a.Hosts, func(h string) bool { return hasHost(b, h) })
	}
	had := t.HttpRoutes
	for _, r := range had {
		var mine []*ingressv1.HttpRoute
		for _, o := range own {
			if shares(o, r) && maps.Equal(o.RequestHeaders, r.RequestHeaders) { // else another kind of service: a function's gateway needs its header
				mine = append(mine, o)
			}
		}
		for _, o := range mine {
			part := r
			if rest := slices.DeleteFunc(slices.Clone(r.Hosts), func(h string) bool { return hasHost(o, h) }); len(mine) > 1 && len(rest) > 0 {
				part = proto.Clone(r).(*ingressv1.HttpRoute)
				part.Id = freeID(t, r.Id)
				part.Hosts = slices.DeleteFunc(part.Hosts, func(h string) bool { return !hasHost(o, h) })
				r.Hosts = rest
				t.HttpRoutes = append(t.HttpRoutes, part)
			}
			part.Endpoints = append(part.Endpoints, o.Endpoints...)
		}
	}
	if behind {
		return
	}
	had = slices.Clone(t.HttpRoutes) // with the parts
	for _, o := range own {
		o.Hosts = slices.DeleteFunc(o.Hosts, func(h string) bool {
			return slices.ContainsFunc(had, func(r *ingressv1.HttpRoute) bool {
				return r.ResourceId == o.ResourceId && r.Exposure == o.Exposure && hasHost(r, h)
			})
		})
		if len(o.Hosts) > 0 { // in a release, a name that only the version before it has
			o.Id = freeID(t, o.Id)
			t.HttpRoutes = append(t.HttpRoutes, o)
		}
	}
}

// freeID is id, with a "+" for each route of t that has it already.
func freeID(t *ingressv1.RouteSnapshot, id string) string {
	for slices.ContainsFunc(t.HttpRoutes, func(r *ingressv1.HttpRoute) bool { return r.Id == id }) {
		id += "+"
	}
	return id
}

func hasHost(r *ingressv1.HttpRoute, host string) bool {
	return slices.ContainsFunc(r.Hosts, func(h string) bool { return strings.EqualFold(h, host) })
}

// yieldRoutes leaves each name and each public port in a table to one service.
// Two have it while it moves from one to the other: the old version of the
// first still serves, or ends, or stays because its next deployment failed. Who
// serves has it, and of two that do, the one with the newer deployment. One that
// is paused, or down for a moment, still counts as serving; a release does not
// while only its new version has the name, since nobody has said yes to it yet.
// Open connections are not cut by it.
func yieldRoutes(tables map[string]*ingressv1.RouteSnapshot, deps []*domain.Deployment, leads map[string]string, live map[string]*Rollout) {
	before := map[string][]string{} // version before a release → its names
	trial := func(r *Rollout, host string, eps []*ingressv1.Endpoint) bool {
		if r == nil || r.Stable == "" || newer(r, eps) {
			return false
		}
		if host == "" { // a public port: applySplits has left the endpoints of one version
			return !r.takesPorts() && !slices.ContainsFunc(eps, func(ep *ingressv1.Endpoint) bool { return ep.DeploymentId == r.Stable })
		}
		if before[r.Stable] == nil {
			for _, d := range deps {
				if d.ID == r.Stable {
					snap := ReadSnapshot(d)
					before[r.Stable] = FunctionHosts(&snap)
				}
			}
		}
		return r.Target < 1000 && !slices.Contains(before[r.Stable], host)
	}
	for router, t := range tables {
		claim := func(resID, host string, eps []*ingressv1.Endpoint) claimant {
			c := claimant{res: resID, rank: 2}
			if len(eps) > 0 {
				c.rank = 1
			}
			for _, ep := range eps {
				if c.newest = max(c.newest, ep.DeploymentId); ep.State != ingressv1.EndpointState_ENDPOINT_STATE_DRAINING {
					c.rank = 3
				}
			}
			if lead := leads[resID+" "+router]; c.rank == 2 && lead != "" {
				c.rank, c.newest = 3, lead
			} else if c.rank == 3 && trial(live[resID], host, eps) {
				c.rank = 2
			}
			return c
		}
		hosts, ports := map[string]claimant{}, map[string]claimant{}
		port := func(r *ingressv1.L4Route) string { return l4ID("", r.Protocol, int(r.Port)) }
		for _, r := range t.HttpRoutes {
			for _, h := range r.Hosts {
				h = strings.ToLower(h)
				hosts[h] = hosts[h].or(claim(r.ResourceId, h, r.Endpoints))
			}
		}
		for _, r := range t.L4Routes {
			ports[port(r)] = ports[port(r)].or(claim(r.ResourceId, "", r.Endpoints))
		}
		t.HttpRoutes = slices.DeleteFunc(t.HttpRoutes, func(r *ingressv1.HttpRoute) bool {
			r.Hosts = slices.DeleteFunc(r.Hosts, func(h string) bool {
				h = strings.ToLower(h)
				return claim(r.ResourceId, h, r.Endpoints).yields(hosts[h])
			})
			return len(r.Hosts) == 0
		})
		t.L4Routes = slices.DeleteFunc(t.L4Routes, func(r *ingressv1.L4Route) bool {
			return claim(r.ResourceId, "", r.Endpoints).yields(ports[port(r)])
		})
	}
}

// claimant is a service that has a name or a public port in a table.
type claimant struct {
	res    string
	rank   int    // 1: it only ends what it has, 2: nothing is behind it yet, or a release on trial, 3: it serves
	newest string // deployment
}

func (c claimant) or(o claimant) claimant {
	if cmp.Or(cmp.Compare(c.rank, o.rank), cmp.Compare(c.newest, o.newest), cmp.Compare(c.res, o.res)) < 0 {
		return o
	}
	return c
}

func (c claimant) yields(to claimant) bool { return c.res != to.res || c.rank == 1 && to.rank > 1 }

// addRoutes adds a deployment's endpoints to its resource's routes: one
// HTTP route per resource and port (all its generated and custom hosts),
// one L4 route per TCP proxy. Draining deployments still in their overlap
// serve normally; once stopping they are sent as DRAINING, which routers
// must not give new requests while letting in-flight ones finish. behind:
// another version of the service serves (putRoutes).
func (e *Engine) addRoutes(t *ingressv1.RouteSnapshot, d *domain.Deployment, snap *Snapshot, addrs map[string]string, activators map[activator.Key]bool, ups map[string][]*ingressv1.Endpoint, behind bool) {
	cfg := specOf(snap.Resource).Config
	state, deadline := ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, int64(0)
	if d.State == domain.DeployDraining && d.Step != stepOverlap {
		state = ingressv1.EndpointState_ENDPOINT_STATE_DRAINING
		deadline = d.UpdatedAt.Add(e.stopGrace(d, snap)).UnixMilli()
	}
	endpoints := func(port int, proto string) []*ingressv1.Endpoint {
		if d.State == domain.DeployPaused || e.heldVolume(d.EnvironmentID, snap.Volumes) {
			return nil // nothing wakes it: the router answers the Paused page. Or its volume is on its way to another machine
		}
		if d.State == domain.DeploySleeping && (proto != "udp" || !Frozen(d)) {
			// Asleep: the activator takes the traffic and wakes it (sleep.go). UDP has none; a paused service still
			// gets its datagrams itself, and is woken for them (frozen.go).
			k := activator.Key{Deployment: d.ID, Port: port, Proto: proto}
			if e.sleep.act == nil || proto == "udp" {
				return nil
			}
			addr, err := e.sleep.act.Endpoint(k)
			if err != nil {
				e.log.Warn("activator endpoint", "target", k.String(), "err", err)
				return nil
			}
			activators[k] = true
			return []*ingressv1.Endpoint{{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR, Weight: 1, DeploymentId: d.ID}}
		}
		var out []*ingressv1.Endpoint
		for _, i := range e.inRotation(d.ID, e.servingSet(d, cfg)) { // health-aware (lb.go)
			addr := e.address(snap, addrs, replicaID(d, snap, i), port)
			if addr == "" || snap.Foreign && proto == "udp" {
				continue
			}
			out = append(out, &ingressv1.Endpoint{Address: addr, State: state, DrainDeadlineMs: deadline,
				Weight: 1, DeploymentId: d.ID, Replica: strconv.Itoa(i)})
		}
		return out
	}
	if isolate(snap) { // no port and no container: every domain goes to the function gateway
		e.addFunctionRoutes(t, d, snap, functionEndpoints(d, snap, state, deadline), ups, behind)
		return
	}
	// Web domains are grouped by target port (D73): each its own, else the
	// service's PORT. The PORT route keeps its id (resource:PORT).
	hosts := map[int][]string{}
	var ports []int
	target := "" // the generated domain: routers check custom domains' DNS against it
	for _, dm := range cfg.Domains {
		if dm.Kind == "generated" && target == "" {
			target = dm.Host
		}
		if dm.Kind == "tcp" || dm.Kind == "udp" || dm.Kind == DomainTunnel || dm.Host == "" {
			continue
		}
		p := dm.TargetPort
		if p <= 0 {
			p = snap.Port
		}
		if p <= 0 {
			continue
		}
		if hosts[p] == nil {
			ports = append(ports, p)
		}
		hosts[p] = append(hosts[p], dm.Host)
	}
	var httpEps []*ingressv1.Endpoint
	if snap.Port > 0 {
		httpEps = endpoints(snap.Port, "http")
		ups[d.ResourceID] = append(ups[d.ResourceID], httpEps...) // route rules' targets: the service's PORT
	}
	var own []*ingressv1.HttpRoute
	for _, p := range ports {
		eps := slices.Clone(httpEps)
		if p != snap.Port {
			eps = endpoints(p, "http")
		}
		own = append(own, &ingressv1.HttpRoute{Id: d.ResourceID + ":" + strconv.Itoa(p), Hosts: hosts[p], ResourceId: d.ResourceID, Websockets: true, DnsTarget: target, Sticky: cfg.StickySessions,
			TimeoutMs: uint32(setRouteTimeout.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)).Milliseconds()), Endpoints: eps})
	}
	putRoutes(t, append(own, e.tunnelRoutes(d, snap, httpEps, endpoints)...), behind) // hosts published through n/cf or n/ts (exposures.go)
	if d.State != domain.DeployActive && d.State != domain.DeployDraining && d.State != domain.DeploySleeping && (d.State != domain.DeployDeploying || len(e.liveOf(d.ID)) == 0) {
		return // on its way or failed: HTTP routes only, for the building or deploy failed page; TCP and UDP ports open once it serves
	}
	for _, dm := range cfg.Domains {
		if (dm.Kind != "tcp" && dm.Kind != "udp") || dm.Port == 0 || dm.PublicPort == 0 {
			continue
		}
		id := l4ID(d.ResourceID, dm.Kind, dm.PublicPort)
		var route *ingressv1.L4Route
		for _, r := range t.L4Routes {
			if r.Id == id {
				route = r
			}
		}
		if route == nil {
			route = &ingressv1.L4Route{Id: id, Protocol: dm.Kind, Port: uint32(dm.PublicPort), ResourceId: d.ResourceID, ProxyProtocol: dm.ProxyProtocol && dm.Kind == "tcp"}
			t.L4Routes = append(t.L4Routes, route)
		}
		route.Endpoints = append(route.Endpoints, endpoints(dm.Port, dm.Kind)...)
	}
}

// syncRoutes sends every router its table. ApplyRoutes is synchronous, so
// once it returns the routers route by the new table. It fails when the
// tables cannot be computed or router need failed ("" = any router).
func (e *Engine) syncRoutes(ctx context.Context, need string) error {
	e.routes.mu.Lock()
	defer e.routes.mu.Unlock()
	tables, meta, activators, err := e.routeTables(ctx)
	if err != nil {
		return err
	}
	if RoutesSyncing != nil {
		RoutesSyncing(ctx, tables, meta)
	}
	shut, statuses := closeRoutes(tables, meta)            // after RoutesSyncing: the HTTP addresses keep the closed ports
	ports, carried, err := e.splitPorts(ctx, tables, meta) // and those of other servers (via.go)
	if err != nil {
		return err
	}
	var others []RouterNode
	if e.routers != nil {
		others = e.routers.List(ctx, slices.Sorted(maps.Keys(ports))) // none on an installation with one machine
	}
	e.nameCarriers(carried)
	e.nodeRoutes.note(ports, meta)
	e.spanRoutes(tables, slices.ContainsFunc(others, func(n RouterNode) bool { return n.Public }))
	infos := routeInfos(tables, meta)
	maps.Copy(infos, carried)
	e.checkNames(infos)
	maps.Copy(infos, shut)
	var errs []error
	behind := false // a router keeps its old table
	for id, t := range tables {
		in, err := e.comps.Ingress(id)
		if err != nil { // not running, or gone: its routes must not look served
			statuses = append(statuses, unreachable(id, t, err)...)
		}
		// The router keeps a newer table over a stale one (a clock that went back
		// since a restart): resend above its generation, or the table never lands.
		for try := 0; err == nil && try < 2; try++ {
			e.routes.gen = max(e.routes.gen+1, uint64(time.Now().UnixNano()))
			t.Generation = e.routes.gen
			var res *connect.Response[ingressv1.ApplyRoutesResponse]
			res, err = in.ApplyRoutes(ctx, connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: t}))
			if err != nil || res.Msg.AppliedGeneration <= t.Generation { // not stale (that is retried): what it serves now
				statuses = append(statuses, routerStatuses(ctx, id, t, res, err, func(ctx context.Context) (*connect.Response[ingressv1.GetStatusResponse], error) {
					return in.GetStatus(ctx, connect.NewRequest(&ingressv1.GetStatusRequest{}))
				})...)
			}
			if err == nil {
				if res.Msg.AppliedGeneration <= t.Generation {
					break
				}
				e.routes.gen = res.Msg.AppliedGeneration
				if try == 1 {
					err = fmt.Errorf("the router keeps generation %d over ours", res.Msg.AppliedGeneration)
				}
			}
		}
		if err != nil {
			behind = true
			err = fmt.Errorf("router %s: %w", id, err)
			if id != need && need != "" {
				e.log.Warn("sync routes", "err", err)
				continue
			}
			errs = append(errs, err)
		}
	}
	if e.routers != nil {
		if err := e.syncNodeRouters(ctx, others, tables, meta, ports); err != nil && ctx.Err() == nil {
			behind = true
			e.log.Warn("sending the routers on nodes their routes (tried again soon)", "err", err)
		}
	}
	statuses = append(statuses, e.carriedStatuses(carried)...)
	maps.Copy(infos, carried)
	e.noteRouteErrors(ctx, infos, statuses)
	// Only now: until a router has its new table it still sends traffic to the
	// activator, and one that did not get it goes on doing so.
	if e.sleep.act != nil && !behind {
		e.sleep.act.Retain(activators)
	}
	return errors.Join(errs...)
}
