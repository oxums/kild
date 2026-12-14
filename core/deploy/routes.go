package deploy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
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

type routeSync struct {
	mu   sync.Mutex // one sync at a time
	gen  uint64
	kick chan struct{}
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
	routers, err := e.comps.Instances(ctx, KindIngress)
	if err != nil {
		return nil, err
	}
	tables := map[string]*ingressv1.RouteSnapshot{}
	for _, r := range routers {
		if r.Enabled {
			tables[r.ID] = &ingressv1.RouteSnapshot{} // also routers left with no routes: they must drop the old ones
		}
	}
	var deps []*domain.Deployment
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployActive, domain.DeployDraining, domain.DeploySleeping}}, page)
		if err != nil {
			return nil, err
		}
		deps = append(deps, list.Items...)
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	addrs := map[string]map[string]string{}   // network instance → workload id → ipv4
	activators := map[activator.Key]bool{}    // sleeping deployments' targets in use
	meta := map[string]RouteMeta{}            // resource id → where it lives (router rules, router_seam.go)
	ups := map[string][]*ingressv1.Endpoint{} // resource id → HTTP endpoints, public or not (route rules' targets)
	for _, d := range deps {
		snap := ReadSnapshot(d)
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
				return nil, err
			}
		}
		e.addRoutes(tables[rid], d, &snap, addrs[nid], activators, ups)
		meta[d.ResourceID] = RouteMeta{ProjectID: snap.ProjectID, EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, Name: resourceName(snap.Resource)}
	}
	if DecorateRoutes != nil { // seam: router rules, pages, maintenance, uploaded certificates (core/router/edge)
		DecorateRoutes(ctx, tables, meta, ups)
	}
	if e.sleep.act != nil {
		e.sleep.act.Retain(activators)
	}
	for _, t := range tables {
		sort.Slice(t.HttpRoutes, func(i, j int) bool { return t.HttpRoutes[i].Id < t.HttpRoutes[j].Id })
		sort.Slice(t.L4Routes, func(i, j int) bool { return t.L4Routes[i].Id < t.L4Routes[j].Id })
	}
	return tables, nil
}

func (e *Engine) attachments(ctx context.Context, nid string) (map[string]string, error) {
	n, err := e.comps.Network(nid)
	if err != nil {
		return nil, err
	}
	res, err := n.ListAttachments(ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
	if err != nil {
		return nil, fmt.Errorf("network %s: %w", nid, err)
	}
	out := map[string]string{}
	for _, a := range res.Msg.Attachments {
		out[a.WorkloadId] = a.Ipv4
	}
	return out, nil
}

// addRoutes adds a deployment's endpoints to its resource's routes: one
// HTTP route per resource and port (all its generated and custom hosts),
// one L4 route per TCP proxy. Draining deployments still in their overlap
// serve normally; once stopping they are sent as DRAINING, which routers
// must not give new requests while letting in-flight ones finish.
func (e *Engine) addRoutes(t *ingressv1.RouteSnapshot, d *domain.Deployment, snap *Snapshot, addrs map[string]string, activators map[activator.Key]bool, ups map[string][]*ingressv1.Endpoint) {
	cfg := specOf(snap.Resource).Config
	state, deadline := ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, int64(0)
	if d.State == domain.DeployDraining && d.Step != stepOverlap {
		state = ingressv1.EndpointState_ENDPOINT_STATE_DRAINING
		deadline = d.UpdatedAt.Add(e.stopGrace(snap)).UnixMilli()
	}
	endpoints := func(port int, proto string) []*ingressv1.Endpoint {
		if d.State == domain.DeploySleeping {
			// Asleep: the activator takes the traffic and wakes it (sleep.go). UDP has none.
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
		for _, i := range e.inRotation(d.ID, cfg.replicas()) { // health-aware (lb.go)
			ip := addrs[workloadID(d.ID, i)]
			if ip == "" {
				continue // not attached (yet, or any more)
			}
			out = append(out, &ingressv1.Endpoint{Address: net.JoinHostPort(ip, strconv.Itoa(port)), State: state, DrainDeadlineMs: deadline,
				Weight: 1, DeploymentId: d.ID, Replica: strconv.Itoa(i)})
		}
		return out
	}
	var hosts []string
	target := "" // the generated domain: routers check custom domains' DNS against it
	for _, dm := range cfg.Domains {
		if dm.Kind != "tcp" && dm.Kind != "udp" && dm.Host != "" {
			hosts = append(hosts, dm.Host)
		}
		if dm.Kind == "generated" && target == "" {
			target = dm.Host
		}
	}
	var httpEps []*ingressv1.Endpoint
	if snap.Port > 0 {
		httpEps = endpoints(snap.Port, "http")
		ups[d.ResourceID] = append(ups[d.ResourceID], httpEps...)
	}
	if len(hosts) > 0 && snap.Port > 0 {
		id := d.ResourceID + ":" + strconv.Itoa(snap.Port)
		var route *ingressv1.HttpRoute
		for _, r := range t.HttpRoutes {
			if r.Id == id {
				route = r
			}
		}
		if route == nil {
			route = &ingressv1.HttpRoute{Id: id, Hosts: hosts, ResourceId: d.ResourceID, Websockets: true, DnsTarget: target, Sticky: cfg.StickySessions,
				TimeoutMs: uint32(setRouteTimeout.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)).Milliseconds())}
			t.HttpRoutes = append(t.HttpRoutes, route)
		}
		route.Endpoints = append(route.Endpoints, httpEps...)
	}
	for _, dm := range cfg.Domains {
		if (dm.Kind != "tcp" && dm.Kind != "udp") || dm.Port == 0 || dm.PublicPort == 0 {
			continue
		}
		id := d.ResourceID + ":" + dm.Kind + ":" + strconv.Itoa(dm.PublicPort)
		var route *ingressv1.L4Route
		for _, r := range t.L4Routes {
			if r.Id == id {
				route = r
			}
		}
		if route == nil {
			route = &ingressv1.L4Route{Id: id, Protocol: dm.Kind, Port: uint32(dm.PublicPort), ResourceId: d.ResourceID}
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
	tables, err := e.RouteTables(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for id, t := range tables {
		in, err := e.comps.Ingress(id)
		// The router keeps a newer table over a stale one (a clock that went back
		// since a restart): resend above its generation, or the table never lands.
		for try := 0; err == nil && try < 2; try++ {
			e.routes.gen = max(e.routes.gen+1, uint64(time.Now().UnixNano()))
			t.Generation = e.routes.gen
			var res *connect.Response[ingressv1.ApplyRoutesResponse]
			if res, err = in.ApplyRoutes(ctx, connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: t})); err == nil {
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
			err = fmt.Errorf("router %s: %w", id, err)
			if id != need && need != "" {
				e.log.Warn("sync routes", "err", err)
				continue
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
