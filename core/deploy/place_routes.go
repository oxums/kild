package deploy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Routers on several machines (D356). After the server's own routers have their
// tables, every node that accepts public traffic gets the default router's, with
// what core/router.NodeTable changes for it, and the certificates the server's
// router has. A node that does not answer keeps its last table and certificates
// and gets the newest ones with the first sync after it is back. A node that only
// carries ports of services gets those and nothing else (via.go).

// RouterInstance is the name of a node's router under its agent.
const RouterInstance = "router"

// RouterNode is a node with a router.
type RouterNode struct {
	ID      string
	Ready   bool // it answers, and its router runs
	Public  bool // it accepts public traffic: its router serves every domain. false: only the ports it carries
	Carries bool // ports go through it. false: whatever says so, they close on it
}

// NodeRouters is what the engine asks about routers on other nodes (core/api over core/nodes and core/mesh).
type NodeRouters interface {
	// List is every node that accepts public traffic, and those of carry, which ports go through, that may carry any
	// or did a moment ago. It also starts their routers, and removes one from a node that needs none any more.
	List(ctx context.Context, carry []string) []RouterNode
	// Carrier is what people see of a server that ports go through.
	Carrier(node string) Carrier
	// Unreached says why nobody from outside gets to a public port that is open, "" when that is not known (D437).
	// everywhere: at none of the machines it is open on.
	Unreached(p RoutePort) (why string, everywhere bool)
	// Route says which environments these nodes send traffic into (core/mesh).
	Route(ctx context.Context, routed map[string][]string) error
	// Doors are where a node reaches Engine.Front ("": it cannot), and the router that gets HTTP challenges.
	Doors() (front, challenge string)
	// Told says how sending a node its table went. certs is why its certificates may be old.
	Told(node string, statuses []*ingressv1.RouteStatus, certs, err error)
}

// SetNodeRouters installs them. Call before Start.
func (e *Engine) SetNodeRouters(r NodeRouters) { e.routers = r }

var (
	setFailDial = config.NewDuration("placement.failover.dial_timeout", time.Second, config.GroupOf("Placement"), config.UnitOf("ms"), config.Range(50, 60_000), config.IsAdvanced(),
		config.Desc("Give up on a connection after", "With replicas on several nodes: how long a router waits for a replica to take a connection before it sends the request to another one. A dead machine never answers, so this is what a request that meets it first loses."))
	setFailUnacked = config.NewDuration("placement.failover.unacked_timeout", 5*time.Second, config.GroupOf("Placement"), config.UnitOf("ms"), config.Range(500, 600_000), config.IsAdvanced(),
		config.Desc("End a silent connection after", "With replicas on several nodes: how long data sent to a replica may stay unacknowledged by its machine before the connection counts as dead (TCP_USER_TIMEOUT). It is about the machine, not the app: a slow answer is no reason."))
	setFailDown = config.NewDuration("placement.failover.down", 10*time.Second, config.GroupOf("Placement"), config.UnitOf("ms"), config.Range(100, 3_600_000), config.IsAdvanced(),
		config.Desc("Leave out a dead replica for", "With replicas on several nodes: how long a router sends nothing to a replica whose machine did not answer, before one request tries it again."))
	setFailTry = config.NewDuration("placement.failover.try", 8*time.Second, config.GroupOf("Placement"), config.UnitOf("ms"), config.Range(100, 600_000), config.IsAdvanced(),
		config.Desc("Look for another replica for", "With replicas on several nodes: how long one request may look for a replica that answers. Keep it above the two waits before it together."))
	setPreferLocal = config.NewInt("placement.routers.prefer_local", 100, config.GroupOf("Placement"), config.Range(1, 1000), config.IsAdvanced(),
		config.Desc("Prefer replicas on the same node", "How many times more requests a node's router sends to a replica on its own machine than to one on another. 1: all replicas get the same."))
	setCertsEvery = config.NewDuration("placement.routers.certificates_every", 5*time.Minute, config.GroupOf("Placement"), config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), config.IsAdvanced(),
		config.Desc("Send renewed certificates every", "How often the server's router is asked for certificates it renewed, for the routers on other nodes. New domains do not wait for it."))
	setRouterTimeout = config.NewDuration("placement.routers.timeout", 30*time.Second, config.GroupOf("Placement"), config.UnitOf("ms"), config.Range(1000, 600_000), config.IsAdvanced(),
		config.Desc("Wait for a node's router", "How long a router on another node may take to use a new route table. Deployments wait only for placement.ask_timeout of it."))
)

// nodeRoutes is what the engine remembers about routers on other nodes; losing it costs one more send.
type nodeRoutes struct {
	mu      sync.Mutex
	sent    map[string]sentTable
	busy    map[string]bool
	again   map[string]bool // a newer table came while the node was busy
	certs   []*ingressv1.HostCertificate
	certsAt time.Time
	noCerts error
	routed  bool                 // some node was told to route
	served  map[string]time.Time // route and deployment → when a table last had them; for a carried port with its node before them
	whole   map[string]time.Time // node → when it last got every route, not only the ports it carries

	said    map[string]map[string]*ingressv1.RouteStatus // node → L4 route id → what its router said last of a port it carries
	carried map[string][]nodes.CarriedPort               // node → its ports
	vias    map[string]string                            // L4 route id → its server in the last sync; routes.mu guards it

	relay     relay // Relay's (relay.go)
	front     atomic.Pointer[frontTable]
	dial      sync.Once
	transport *http.Transport // Front's
}

// frontTable is what Front answers for, by front key: the addresses, and the rules nobody applied yet.
type frontTable struct {
	to     map[string][]string
	guards map[string][]router.Rule
}

type sentTable struct {
	sum [sha256.Size]byte
	gen uint64
}

func (e *Engine) failover() *ingressv1.Failover {
	ms := func(s config.DurationSetting) uint32 { return uint32(s.Get(e.cfg, config.Instance).Milliseconds()) } //nolint:gosec // settings with a range
	return &ingressv1.Failover{DialTimeoutMs: ms(setFailDial), UnackedTimeoutMs: ms(setFailUnacked), DownMs: ms(setFailDown), TryMs: ms(setFailTry)}
}

// elsewhere is the machine an endpoint's replica is on, "" for the server's.
func (e *Engine) elsewhere(ep *ingressv1.Endpoint) string {
	if ep.DeploymentId == "" || router.Loopback(ep.Address) {
		return ""
	}
	i, err := strconv.Atoi(ep.Replica)
	if err != nil {
		return ""
	}
	return e.fleet.Node(workloadID(ep.DeploymentId, i))
}

// spanRoutes prepares the server's own tables for replicas and routers on other machines.
func (e *Engine) spanRoutes(tables map[string]*ingressv1.RouteSnapshot, several bool) {
	if !several && (e.fleet == nil || !e.fleet.Book.Away()) {
		return
	}
	f := e.failover()
	for _, t := range tables {
		router.Span(t, func(ep *ingressv1.Endpoint) bool { return e.elsewhere(ep) != "" }, f, several)
	}
}

// DefaultRouter is the server's router whose table the nodes get.
func (e *Engine) DefaultRouter(ctx context.Context) (string, error) {
	list, err := e.comps.Instances(ctx, KindIngress)
	if err != nil {
		return "", err
	}
	list = slices.DeleteFunc(slices.Clone(list), func(ci *domain.ComponentInstance) bool { return !ci.Enabled || IsExposure(ci) })
	if i := slices.IndexFunc(list, func(ci *domain.ComponentInstance) bool { return ci.IsDefault }); i >= 0 {
		return list[i].ID, nil
	}
	if len(list) == 0 {
		return "", nil
	}
	return list[0].ID, nil
}

// syncNodeRouters sends every node with a router its table: every route, or the
// ports it carries. It waits for them only for a moment: a machine that is slow
// or gone must not hold up a deployment, and routers get over an endpoint that
// went (failover).
func (e *Engine) syncNodeRouters(ctx context.Context, list []RouterNode, tables map[string]*ingressv1.RouteSnapshot, meta map[string]RouteMeta, ports map[string][]*ingressv1.L4Route) error {
	nr := &e.nodeRoutes
	if len(list) == 0 {
		nr.mu.Lock()
		was := nr.routed
		nr.routed, nr.certs, nr.sent, nr.said = false, nil, nil, nil
		nr.mu.Unlock()
		if !was {
			return nil
		}
		nr.front.Store(nil)
		nr.relay.set(nil)
		return e.routers.Route(ctx, nil)
	}
	id, err := e.DefaultRouter(ctx)
	if err != nil {
		return err
	}
	own := tables[id]
	if own == nil {
		own = &ingressv1.RouteSnapshot{} // no router on the server: nothing is public
	}
	envs := map[string]bool{}
	for _, r := range own.HttpRoutes {
		if x := meta[r.ResourceId]; x.EnvironmentID != "" && r.Exposure == "" {
			envs[x.EnvironmentID] = true
		}
	}
	for _, r := range own.L4Routes {
		if x := meta[r.ResourceId]; x.EnvironmentID != "" {
			envs[x.EnvironmentID] = true
		}
	}
	routed, serves, whole := map[string][]string{}, slices.Sorted(maps.Keys(envs)), false
	for _, n := range list {
		if !n.Carries { // not any more: the settings of services may still name it
			delete(ports, n.ID)
		}
		routed[n.ID] = carriedEnvs(ports[n.ID], meta)
		if n.Public {
			whole = true
			routed[n.ID] = slices.Compact(slices.Sorted(slices.Values(slices.Concat(serves, routed[n.ID]))))
		}
	}
	nr.serve(own, list, ports)
	nr.relay.set(relayPorts(list, own, ports))
	reaches := e.nodesReach()
	here := func(*ingressv1.Endpoint) bool { return false }
	if whole {
		_, front := router.NodeTable(own, router.Node{Front: "front", Reaches: reaches, Here: here})
		nr.front.Store(&frontTable{to: front, guards: router.Guards(own)}) // first: a port made private is private also when the nodes cannot be told
	} else {
		nr.front.Store(nil)
		nr.mu.Lock()
		nr.certs = nil
		nr.mu.Unlock()
	}
	if err := e.routers.Route(ctx, routed); err != nil {
		return fmt.Errorf("let the routers on nodes reach their services: %w", err)
	}
	door, challenge := e.routers.Doors()
	side := router.Node{Front: door, Challenge: challenge, Failover: e.failover(), Prefer: uint32(setPreferLocal.Get(e.cfg, config.Instance)), //nolint:gosec // a setting with a range
		Reaches: reaches, Here: here}
	var certs []*ingressv1.HostCertificate
	all := true
	if whole {
		first, _ := router.NodeTable(own, side)
		certs, all = e.nodeCertificates(ctx, id, router.WantsCertificate(first))
	}
	var late atomic.Bool
	var wg sync.WaitGroup
	for _, n := range list {
		if !n.Ready {
			continue
		}
		mine := side
		mine.Here = func(ep *ingressv1.Endpoint) bool { return e.elsewhere(ep) == n.ID }
		t := router.PortsTable(ports[n.ID], mine)
		if n.Public {
			every, _ := router.NodeTable(own, mine)
			router.WithCertificates(every, certs)
			every.KeepCertificates = !all
			every.L4Routes = append(every.L4Routes, t.L4Routes...)
			t = every
		}
		wg.Go(func() {
			if e.tellRouter(context.WithoutCancel(ctx), n.ID, t, ports[n.ID]) && late.Load() {
				e.routes.request() // the sync that sent it did not wait to hear how its ports are
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(SetAskTimeout.Get(e.cfg, config.Instance)):
	}
	late.Store(true)
	return nil
}

// nodeCertificates are the certificates the server's router has for hosts,
// asked for again when one is missing or it is time. They are only in memory.
// all: these are all it has; else the nodes keep what they have as well.
func (e *Engine) nodeCertificates(ctx context.Context, id string, hosts []string) (certs []*ingressv1.HostCertificate, all bool) {
	nr := &e.nodeRoutes
	nr.mu.Lock()
	certs, at := nr.certs, nr.certsAt
	all = nr.noCerts == nil
	nr.mu.Unlock()
	missing := slices.ContainsFunc(hosts, func(h string) bool {
		return !slices.ContainsFunc(certs, func(c *ingressv1.HostCertificate) bool { return router.Covers(c.Hosts, h) })
	})
	if len(hosts) == 0 || all && !missing && time.Since(at) < setCertsEvery.Get(e.cfg, config.Instance) {
		return certs, true
	}
	in, err := e.comps.Ingress(id)
	if err == nil {
		cctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance)) // a deployment waits for this
		defer cancel()
		var res *connect.Response[ingressv1.ExportCertificatesResponse]
		if res, err = in.ExportCertificates(cctx, connect.NewRequest(&ingressv1.ExportCertificatesRequest{Hosts: hosts})); err == nil {
			certs = res.Msg.Certificates
		}
	}
	nr.mu.Lock()
	defer nr.mu.Unlock()
	if err != nil {
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			err = fmt.Errorf("the router %s cannot hand out its certificates, so the nodes have no HTTPS. Use n/caddy as the default router (Settings, Components)", id)
		}
		if nr.noCerts == nil || nr.noCerts.Error() != err.Error() {
			e.log.Warn("reading certificates for the routers on nodes (they keep what they have)", "router", id, "err", err)
		}
		nr.noCerts = err
		return certs, false
	}
	nr.certs, nr.certsAt, nr.noCerts = certs, time.Now(), nil
	return certs, true
}

// tellRouter gives one node's router its table, unless it holds that one. One
// call per node at a time; what comes meanwhile asks for another sync. ports are
// those it carries: news says that one of them changed.
func (e *Engine) tellRouter(ctx context.Context, node string, t *ingressv1.RouteSnapshot, ports []*ingressv1.L4Route) (news bool) {
	nr := &e.nodeRoutes
	nr.mu.Lock()
	if nr.busy[node] {
		nr.again[node] = true
		nr.mu.Unlock()
		return false
	}
	if nr.busy == nil {
		nr.busy, nr.again = map[string]bool{}, map[string]bool{}
	}
	nr.busy[node] = true
	held := nr.sent[node]
	nr.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, setRouterTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	now, statuses, err := e.applyOn(ctx, node, t, held, ports)
	nr.mu.Lock()
	if nr.sent == nil {
		nr.sent = map[string]sentTable{}
	}
	nr.sent[node] = now
	if err == nil {
		news = nr.hear(node, ports, statuses)
	}
	nr.busy[node] = false
	again := nr.again[node]
	nr.again[node] = false
	certs := nr.noCerts
	nr.mu.Unlock()
	if err == nil && certs != nil && len(router.WantsCertificate(t)) > 0 && !slices.ContainsFunc(statuses, (*ingressv1.RouteStatus).GetCertificateReady) {
		err = certs // no HTTPS at all: no visitor should be sent there
	}
	e.routers.Told(node, statuses, certs, err)
	if again {
		e.routes.request()
	}
	return news
}

func (e *Engine) applyOn(ctx context.Context, node string, t *ingressv1.RouteSnapshot, held sentTable, ports []*ingressv1.L4Route) (sentTable, []*ingressv1.RouteStatus, error) {
	in, err := e.comps.Ingress(AgentID(node, RouterInstance))
	if err != nil {
		return sentTable{}, nil, err
	}
	t.Generation = 0
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(t)
	if err != nil {
		return sentTable{}, nil, err
	}
	now := sentTable{sum: sha256.Sum256(raw)}
	if held.gen != 0 && held.sum == now.sum {
		if st, err := in.GetStatus(ctx, connect.NewRequest(&ingressv1.GetStatusRequest{})); err == nil && st.Msg.AppliedGeneration == held.gen && !portShut(st.Msg.Statuses, ports) {
			return held, st.Msg.Statuses, nil
		}
	}
	now.gen = max(held.gen+1, uint64(time.Now().UnixNano())) //nolint:gosec // after 1970
	for range 2 {
		t.Generation = now.gen
		res, err := in.ApplyRoutes(ctx, connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: t}))
		if err != nil {
			return sentTable{}, nil, err
		}
		got := res.Msg.AppliedGeneration
		if got <= now.gen {
			return now, res.Msg.Statuses, nil
		}
		if got >= 1<<62 { // no clock gets there: a node that wants no newer table
			break
		}
		now.gen = got + 1 // it has one of a server whose clock was ahead
	}
	return sentTable{}, nil, errors.New("its router keeps an older route table and refuses this server's. Restart its agent: sudo systemctl restart kild-agent")
}

// portShut reports whether a router could not open one of the ports it carries. It
// tries again only with a table, and whatever had the port may be gone by now.
func portShut(statuses []*ingressv1.RouteStatus, ports []*ingressv1.L4Route) bool {
	return slices.ContainsFunc(statuses, func(st *ingressv1.RouteStatus) bool {
		return st.State == ingressv1.RouteState_ROUTE_STATE_ERROR && st.L4 != nil && !st.L4.Listening &&
			slices.ContainsFunc(ports, func(r *ingressv1.L4Route) bool { return r.Id == st.RouteId })
	})
}

// servedFor is how long after a deployment left the routes a node may still send log lines about it.
const servedFor = 10 * time.Minute

// serve notes what the nodes' routers have in their tables from now on.
func (nr *nodeRoutes) serve(own *ingressv1.RouteSnapshot, list []RouterNode, ports map[string][]*ingressv1.L4Route) {
	nr.mu.Lock()
	defer nr.mu.Unlock()
	nr.routed = true
	if nr.served == nil {
		nr.served, nr.whole = map[string]time.Time{}, map[string]time.Time{}
	}
	now := time.Now()
	for _, n := range list {
		if n.Public {
			nr.whole[n.ID] = now
		}
		for _, r := range ports[n.ID] {
			for _, ep := range r.Endpoints {
				nr.served[n.ID+"\x00"+r.Id+"\x00"+ep.DeploymentId] = now
			}
		}
	}
	for _, r := range own.HttpRoutes {
		if r.Exposure == "" {
			for _, ep := range r.Endpoints {
				nr.served[r.Id+"\x00"+ep.DeploymentId] = now
			}
		}
	}
	old := func(_ string, at time.Time) bool { return now.Sub(at) > servedFor }
	maps.DeleteFunc(nr.served, old)
	maps.DeleteFunc(nr.whole, old)
	maps.DeleteFunc(nr.said, func(node string, _ map[string]*ingressv1.RouteStatus) bool {
		return !slices.ContainsFunc(list, func(n RouterNode) bool { return n.ID == node })
	})
}

// RouterServes reports whether a node's router was given a route with a
// deployment: what a node's access log says about any other is made up.
func (e *Engine) RouterServes(node, route, deployment string) bool {
	nr := &e.nodeRoutes
	nr.mu.Lock()
	defer nr.mu.Unlock()
	key := route + "\x00" + deployment
	_, carried := nr.served[node+"\x00"+key]
	_, whole := nr.whole[node]
	_, ok := nr.served[key]
	return strings.Count(key, "\x00") == 1 && (carried || whole && ok)
}

// Front answers what a node's router sends to the server because only the
// server can reach it: a sleeping service's activator, functions, sandboxes.
// The router applied the route's rules already, but for private sandbox ports,
// whose token no node is given. Callers let only the addresses of nodes with a
// router in.
func (e *Engine) Front() http.Handler {
	nr := &e.nodeRoutes
	nr.dial.Do(func() {
		nr.transport = &http.Transport{MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) { // a machine that is gone must not hold a visitor
				return (&net.Dialer{Timeout: setFailDial.Get(e.cfg, config.Instance)}).DialContext(ctx, network, addr)
			}}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get(router.FrontHeader)
		var to []string
		if m := e.nodeRoutes.front.Load(); m != nil {
			to = m.to[key]
			if rs := m.guards[key]; len(to) > 0 && len(rs) > 0 {
				res := guard(rs, r)
				if res.Outcome != "service" {
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					w.Header().Set("Cache-Control", "no-store")
					w.WriteHeader(res.Status)
					_, _ = io.WriteString(w, res.Body)
					return
				}
				for k, v := range res.ResponseHeaders {
					w.Header().Add(k, v)
				}
			}
		}
		if len(to) == 0 {
			http.Error(w, "Kild: nothing answers for this address any more. The routers get the new route table in a moment.", http.StatusBadGateway)
			return
		}
		addr := to[rand.IntN(len(to))] //nolint:gosec // any of them
		(&httputil.ReverseProxy{
			Rewrite: func(p *httputil.ProxyRequest) {
				p.Out.URL = &url.URL{Scheme: "http", Host: addr, Path: p.In.URL.Path, RawPath: p.In.URL.RawPath, RawQuery: p.In.URL.RawQuery}
				p.Out.Host = p.In.Host
				p.Out.Header.Del(router.FrontHeader)
				for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} { // the node's router said who the visitor is
					if v, ok := p.In.Header[h]; ok {
						p.Out.Header[h] = v
					}
				}
			},
			Transport: nr.transport, FlushInterval: -1, ErrorLog: slog.NewLogLogger(e.log.Handler(), slog.LevelDebug),
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				e.log.Debug("a request a node's router sent here failed", "for", strings.ToValidUTF8(key, ""), "err", err)
				http.Error(w, "Kild: what runs at this address did not answer. Try again in a moment; its owner sees the reason in Kild.", http.StatusBadGateway)
			},
		}).ServeHTTP(w, r)
	})
}

// guard runs a private port's rules on a request a node's router passed on.
func guard(rs []router.Rule, r *http.Request) *router.Result {
	q := router.Request{Method: r.Method, URL: r.URL.RequestURI(), Headers: map[string]string{}}
	for k, v := range r.Header {
		sep := ", "
		if k == "Cookie" {
			sep = "; "
		}
		q.Headers[k] = strings.Join(v, sep)
	}
	res, err := router.Evaluate(rs, q)
	if err != nil {
		return &router.Result{Outcome: "block", Status: http.StatusBadRequest, Body: "Kild: this request's address cannot be read.\n"}
	}
	return res
}
