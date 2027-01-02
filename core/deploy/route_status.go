package deploy

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Route problems (D78): what the routers say they can't serve, kept from
// every sync (ApplyRoutes' statuses, or GetStatus when the apply failed) and
// shown on the service: a TCP port that can't be opened (in use, no
// privilege), a route left out as invalid, web routes Caddy can't load, and
// every route of a router that can't be reached at all.
//
// Public TCP/UDP ports also get a positive state (RoutePort, D98): listening,
// no running replica, asleep, the app refusing connections, a name that nobody
// can connect by (portnames.go), nobody from outside getting through (D437), or
// an error, with what the router saw (L4Status). A change of either is sent as
// "routes.status" on the environment's topic.

// RouteError is a route of a service its router can't serve.
type RouteError struct {
	Kind    string `json:"kind" enum:"http,tcp,udp" doc:"http: the web domains on Port; tcp/udp: the public port Port."`
	Port    int    `json:"port" doc:"http: the container port its domains go to; tcp/udp: the public port."`
	Message string `json:"message" doc:"What is wrong, why, and how to fix it, as the router says."`
}

// Port states (RoutePort.State).
const (
	PortListening   = "listening"   // open, and the app answered (or nothing has tried yet)
	PortNoReplica   = "no_replica"  // open, but no running replica to send connections to
	PortAsleep      = "asleep"      // UDP of a sleeping service, or a port of another server that this one passes nothing on for: nothing wakes it
	PortStarting    = "starting"    // open, but the service just started and its app does not listen yet (listen.go); or another server is opening it (via.go)
	PortRefusing    = "refusing"    // open, but the app does not answer: nothing listens, or it refused or timed out the last connection
	PortProxied     = "proxied"     // open, but its name leads to Cloudflare's proxy or a tunnel, which carry websites only (portnames.go)
	PortUnreachable = "unreachable" // open, but nobody from outside gets to it (D437), or the server that carries it is away
	PortClosed      = "closed"      // closed on purpose: only the service's HTTP addresses reach it (closed_ports.go)
	PortError       = "error"       // the router can't open it (in use, no privilege, invalid) or can't be reached
)

// RoutePort is the state of a public TCP or UDP port of a service, from the
// last route sync. A port of the service's settings that has none is not
// in a running deployment (staged, building, failed or stopped).
type RoutePort struct {
	Kind            string     `json:"kind" enum:"tcp,udp"`
	Port            int        `json:"port" doc:"The public port."`
	State           string     `json:"state" enum:"listening,no_replica,asleep,starting,refusing,proxied,unreachable,closed,error" doc:"listening: open, the app answered or nothing tried yet; no_replica: open, nothing running behind it; asleep: a sleeping service's port that nothing wakes it by (UDP, or a port of another server while registry.mesh is off); starting: open, the service started and its app does not listen yet, or the server it goes through is opening it (it turns to listening by itself); refusing: open, but the app does not answer (nothing listens for longer than the health check timeout or since it stopped listening, or it refused the last connection); proxied: open, but nobody can connect by its name, which leads to Cloudflare's proxy or a tunnel (websites only); unreachable: nobody from outside gets to it, another server tried or the server it goes through is away; closed: closed on purpose, only the service's HTTP addresses reach it; error: not open, or the router can't be reached."`
	Message         string     `json:"message" doc:"What is happening, why, and how to fix it."`
	Via             string     `json:"via,omitempty" doc:"The server the port is open on instead of this one: a node's id (config.domains, via). Missing: this server, and the nodes that accept public traffic."`
	ViaName         string     `json:"viaName,omitempty" doc:"Its name."`
	Address         string     `json:"address,omitempty" doc:"Where people connect, host:port. Missing while Kild does not know that server's public address."`
	NameShared      bool       `json:"nameShared,omitempty" doc:"Only when proxied: the name is also the one Kild itself is opened at, so its DNS record has to stay and ports need a name of their own (ui.forms.domains.tcp_host)."`
	AppState        string     `json:"appState,omitempty" enum:"listening,starting,refusing" doc:"Only when proxied or unreachable: what the state would be if people got to it."`
	AppMessage      string     `json:"appMessage,omitempty" doc:"Only when proxied or unreachable: the message of appState."`
	Endpoints       int        `json:"endpoints" doc:"Running replicas behind the port."`
	ListenAddresses []string   `json:"listenAddresses,omitempty" doc:"Where the router listens (0.0.0.0:p and [::]:p)."`
	LastError       string     `json:"lastError,omitempty" doc:"The last failed connection from the router to the app."`
	LastErrorAt     *time.Time `json:"lastErrorAt,omitempty"`
	LastOKAt        *time.Time `json:"lastOkAt,omitempty" doc:"The last connection the app accepted (or UDP reply)."`
	Connections     uint64     `json:"connections" doc:"TCP connections or UDP sessions since the router started."`
	Active          int        `json:"active" doc:"Open TCP connections or UDP sessions now."`
	Refused         uint64     `json:"refused" doc:"Connections or new UDP clients turned away (no replica, session limit)."`
	ProxyProtocol   bool       `json:"proxyProtocol,omitempty" doc:"Connections start with a PROXY protocol v2 header."`
	Router          string     `json:"router" doc:"The router instance serving it."`
	CheckedAt       time.Time  `json:"checkedAt"`

	upstreams   []string // endpoint addresses, for TestPort
	deployments []string // whose replicas those are
	host        string   // the name people connect by
}

// RouteStatusEvent is the payload of the "routes.status" event (subject: the resource).
type RouteStatusEvent struct {
	ResourceID string       `json:"resourceId"`
	Errors     []RouteError `json:"errors"`
	Ports      []RoutePort  `json:"ports"`
}

type routeInfo struct {
	resID, envID string
	name         string // tcp, udp: the service's
	kind         string
	port         int
	router       string
	asleep       bool
	proxyProto   bool
	closed       bool
	upstreams    []string
	host         string   // tcp, udp: the name people connect by
	appPort      int      // tcp: the port of the app behind it
	deployments  []string // whose replicas those are

	via, viaName string // the server that carries it (via.go), "" for this one
	out          string // why that carries nothing now
	opening      bool   // it has said nothing of the port yet
	trouble      string // why its router does not do as it is told
	onlyHere     bool   // what runs behind it answers on this machine alone
}

// routeInfos maps every route id of tables to its service and port.
func routeInfos(tables map[string]*ingressv1.RouteSnapshot, meta map[string]RouteMeta) map[string]routeInfo {
	out := map[string]routeInfo{}
	for rid, t := range tables {
		for _, rt := range t.HttpRoutes {
			port, _ := strconv.Atoi(strings.TrimRight(strings.TrimPrefix(rt.Id, rt.ResourceId+":"), "+")) // "+": freeID
			out[rt.Id] = routeInfo{resID: rt.ResourceId, envID: meta[rt.ResourceId].EnvironmentID, kind: "http", port: port, router: rid}
		}
		for _, rt := range t.L4Routes {
			in := l4Info(rid, rt, meta[rt.ResourceId])
			in.asleep, in.host = meta[rt.ResourceId].Sleeping, meta[rt.ResourceId].PortHosts[rt.Id]
			out[rt.Id] = in
		}
	}
	return out
}

// l4Info is a public port and the replicas its route sends connections to.
func l4Info(router string, rt *ingressv1.L4Route, m RouteMeta) routeInfo {
	in := routeInfo{resID: rt.ResourceId, envID: m.EnvironmentID, name: m.Name, kind: rt.Protocol, port: int(rt.Port), router: router, proxyProto: rt.ProxyProtocol}
	for _, e := range rt.Endpoints {
		in.upstreams = append(in.upstreams, e.Address)
		if !slices.Contains(in.deployments, e.DeploymentId) {
			in.deployments = append(in.deployments, e.DeploymentId)
		}
		if _, p, err := net.SplitHostPort(e.Address); err == nil && rt.Protocol == "tcp" {
			in.appPort, _ = strconv.Atoi(p)
		}
	}
	return in
}

// routerStatuses is what a router reports after an apply: the response's, or
// GetStatus when the apply failed (a Caddy load error still has statuses).
// When neither answers, every route of the router is an ERROR saying so: a
// router that can't be reached must never leave its routes looking fine.
func routerStatuses(ctx context.Context, router string, t *ingressv1.RouteSnapshot, res *connect.Response[ingressv1.ApplyRoutesResponse], applyErr error,
	get func(context.Context) (*connect.Response[ingressv1.GetStatusResponse], error)) []*ingressv1.RouteStatus {
	if applyErr == nil && res != nil {
		return res.Msg.Statuses
	}
	st, err := get(ctx)
	if err == nil {
		return st.Msg.Statuses
	}
	cause := applyErr
	if cause == nil {
		cause = err
	}
	return unreachable(router, t, cause)
}

// unreachable marks every route of a router ERROR: Kild can't reach it.
func unreachable(router string, t *ingressv1.RouteSnapshot, cause error) []*ingressv1.RouteStatus {
	msg := fmt.Sprintf("Kild can't reach the router %s (%v), so it can't tell whether this is served. The router keeps serving its last table while it runs. "+
		"Check it in Settings › Components (is it running?); the server's log says more: journalctl -u kild.", router, cause)
	var out []*ingressv1.RouteStatus
	for _, rt := range t.GetHttpRoutes() {
		out = append(out, &ingressv1.RouteStatus{RouteId: rt.Id, State: ingressv1.RouteState_ROUTE_STATE_ERROR, Message: msg})
	}
	for _, rt := range t.GetL4Routes() {
		out = append(out, &ingressv1.RouteStatus{RouteId: rt.Id, State: ingressv1.RouteState_ROUTE_STATE_ERROR, Message: msg})
	}
	return out
}

// noRelay is why the server passes nothing on for another one: there is no port for that (nodeRouters.Doors).
const noRelay = "this server passes it on at the port of its image registry, and that is not open to other servers now. " +
	"Turn it on: kild config set registry.mesh true. If it is on, see that the registry is too (registry.enabled) and what the log says of it: journalctl -u kild."

// portOf turns a router's status of an L4 route into the port's state. phase is
// what the app's port says itself (listen.go), and heard until when the router's
// failed connections are out of date.
func portOf(in routeInfo, st *ingressv1.RouteStatus, now time.Time, phase listenPhase, heard time.Time) RoutePort {
	p := RoutePort{Kind: in.kind, Port: in.port, Router: in.router, CheckedAt: now, ProxyProtocol: in.proxyProto, upstreams: in.upstreams, deployments: in.deployments, host: in.host, Via: in.via, ViaName: in.viaName}
	router := "The router"
	if in.via != "" {
		router += " of " + in.viaName
	}
	if in.host != "" {
		p.Address = net.JoinHostPort(in.host, strconv.Itoa(in.port))
	}
	at := func(ms int64) *time.Time {
		if ms <= 0 {
			return nil
		}
		t := time.UnixMilli(ms).UTC()
		return &t
	}
	if l4 := st.GetL4(); l4 != nil {
		p.Endpoints, p.ListenAddresses, p.LastError = int(l4.Endpoints), l4.ListenAddresses, l4.LastDialError
		p.LastErrorAt, p.LastOKAt = at(l4.LastDialErrorMs), at(l4.LastDialOkMs)
		p.Connections, p.Active, p.Refused = l4.Connections, int(l4.Active), l4.Refused
	} else if st.UpstreamHealthy {
		p.Endpoints = len(in.upstreams)
	}
	if heard = heard.UTC(); phase == phaseListening && (p.LastOKAt == nil || heard.After(*p.LastOKAt)) {
		p.LastOKAt = &heard
	}
	up := strings.ToUpper(in.kind)
	switch {
	case in.closed:
		p.State = PortClosed
		p.Message = fmt.Sprintf("Closed: nothing listens on TCP port %d of this server. Only the service's HTTP addresses reach it, with kild-tcp. The port stays this service's; open it again in its Settings › Networking.", in.port)
	case in.out != "":
		p.State = PortUnreachable
		p.Message = fmt.Sprintf("%s To open the port elsewhere: %s <server>, or --here for the server Kild itself runs on.", in.out, in.openedBy())
	case in.opening && in.trouble != "":
		p.State = PortError
		p.Message = fmt.Sprintf("%s could not open %s port %d yet. %s. Kild tries again by itself; the server's page says more: kild nodes show %s", in.viaName, up, in.port, strings.TrimSuffix(in.trouble, "."), in.viaName)
	case in.opening:
		p.State = PortStarting
		p.Message = fmt.Sprintf("%s is opening %s port %d. This takes a few seconds the first time, while its router starts.", in.viaName, up, in.port)
	case st.State == ingressv1.RouteState_ROUTE_STATE_ERROR:
		p.State, p.Message = PortError, st.Message
	case p.Endpoints == 0 && !st.UpstreamHealthy && in.asleep && in.kind == "tcp" && in.via != "": // no relay
		p.State = PortAsleep
		p.Message = fmt.Sprintf("The service is asleep, and a connection through %s does not wake it: %s Or turn sleeping off in the service's Settings › Sleep.", in.viaName, noRelay)
	case p.Endpoints == 0 && !st.UpstreamHealthy && in.onlyHere: // no relay either; what runs in a cluster has no UDP
		p.State = PortError
		p.Message = fmt.Sprintf("%s listens on %s port %d, but it does not reach the service, which answers only on the server Kild itself is on: %s Or open the port there instead: %s --here", router, up, in.port, noRelay, in.openedBy())
	case p.Endpoints == 0 && !st.UpstreamHealthy && in.asleep:
		p.State = PortAsleep
		p.Message = "The service is asleep and nothing wakes it from UDP (only web requests and TCP connections do). Start it from its menu, or turn sleeping off in its Settings › Sleep."
	case p.Endpoints == 0 && !st.UpstreamHealthy:
		p.State = PortNoReplica
		p.Message = fmt.Sprintf("%s listens on %s port %d, but no replica of the service is running to send connections to, so they are closed at once. "+
			"Check the service's latest deployment and its logs (crashed, stopped, or still starting).", router, up, in.port)
	case phase == phaseStarting:
		p.State = PortStarting
		p.Message = fmt.Sprintf("%s listens on %s port %d, but nothing listens on port %d in the service yet: it is still starting. "+
			"This is usual while an app loads, and the port answers by itself once it is done. Its logs say how far it is.", router, up, in.port, in.appPort)
	case phase == phaseOverdue || phase == phaseStopped:
		p.State = PortRefusing
		what := fmt.Sprintf("nothing listens on port %d in the service, though it started a while ago", in.appPort)
		if phase == phaseStopped {
			what = fmt.Sprintf("nothing listens on port %d in the service any more, though its process still runs", in.appPort)
		}
		p.Message = fmt.Sprintf("%s listens on %s port %d, but %s. Make sure the app listens on that port on 0.0.0.0 (all interfaces), not 127.0.0.1, "+
			"and read the end of its logs. The port answers by itself once the app does.", router, up, in.port, what)
	case p.LastErrorAt != nil && (p.LastOKAt == nil || p.LastErrorAt.After(*p.LastOKAt)):
		p.State = PortRefusing
		p.Message = fmt.Sprintf("%s listens on %s port %d, but the app refused the last connection (%s). "+
			"Make sure it listens on its port on 0.0.0.0 (all interfaces), not 127.0.0.1, and has finished starting; its logs show the connections that failed.", router, up, in.port, p.LastError)
	default:
		p.State = PortListening
		p.Message = fmt.Sprintf("Open: the%s listens on %s port %d", strings.TrimPrefix(router, "The"), up, in.port)
		if len(p.ListenAddresses) > 0 {
			p.Message += " (" + strings.Join(p.ListenAddresses, ", ") + ")"
		}
		if p.LastOKAt != nil {
			p.Message += " and the app accepted its last connection."
		} else {
			p.Message += "; no connection has reached the app yet."
		}
	}
	if in.via != "" && in.host == "" && in.out == "" && !in.opening {
		p.Message += fmt.Sprintf(" Kild does not know at which address people reach %s; an admin can name it: kild nodes set %s --address <its public IP>", in.viaName, in.viaName)
	}
	return p
}

// noteRouteErrors keeps the routers' errors and port states by resource and
// emits routes.status for each resource whose errors or port states changed.
// Callers hold routes.mu.
func (e *Engine) noteRouteErrors(ctx context.Context, infos map[string]routeInfo, statuses []*ingressv1.RouteStatus) {
	now := time.Now().UTC()
	next := map[string][]RouteError{}
	ports := map[string][]RoutePort{}
	envOf := map[string]string{}
	for _, st := range statuses {
		in, ok := infos[st.RouteId]
		if !ok || in.resID == "" {
			continue
		}
		if in.kind == "tcp" || in.kind == "udp" {
			p := e.listen.judge(in, st, now)
			if !in.opening && (p.State == PortListening || p.State == PortStarting || p.State == PortRefusing) {
				if e.NameProxied(p.host) {
					p.sayProxied(p.host == config.PublicHost(e.cfg))
				} else if e.routers != nil {
					switch why, everywhere := e.routers.Unreached(p); {
					case why == "":
					case everywhere:
						p.AppState, p.AppMessage, p.State, p.Message = p.State, p.Message, PortUnreachable, why
					default:
						p.Message += " But not everybody gets to it. " + why
					}
				}
			}
			ports[in.resID] = append(ports[in.resID], p)
			envOf[in.resID] = in.envID
		}
		if st.State != ingressv1.RouteState_ROUTE_STATE_ERROR || st.Message == "" {
			continue
		}
		next[in.resID] = append(next[in.resID], RouteError{Kind: in.kind, Port: in.port, Message: st.Message})
		envOf[in.resID] = in.envID
	}
	for _, list := range next {
		slices.SortFunc(list, func(a, b RouteError) int {
			return strings.Compare(a.Kind+strconv.Itoa(a.Port), b.Kind+strconv.Itoa(b.Port))
		})
	}
	for _, list := range ports {
		slices.SortFunc(list, func(a, b RoutePort) int {
			return strings.Compare(a.Kind+strconv.Itoa(a.Port), b.Kind+strconv.Itoa(b.Port))
		})
	}
	e.routes.statusMu.Lock()
	prevErr, prevPorts, prevEnv := e.routes.errors, e.routes.ports, e.routes.errEnv
	e.routes.statusMu.Unlock()
	var evs []domain.Event
	emit := func(id, env string) {
		evs = append(evs, store.NewEvent(ctx, domain.TopicEnv(env), "routes.status", id, RouteStatusEvent{ResourceID: id, Errors: orEmpty(next[id]), Ports: orEmpty(ports[id])}))
	}
	for id, env := range envOf {
		if env != "" && (!slices.Equal(next[id], prevErr[id]) || !samePorts(ports[id], prevPorts[id])) {
			emit(id, env)
		}
	}
	for id, env := range prevEnv {
		if _, still := envOf[id]; !still && env != "" {
			emit(id, env)
		}
	}
	e.routes.statusMu.Lock()
	e.routes.errors, e.routes.ports, e.routes.errEnv = next, ports, envOf
	e.routes.statusMu.Unlock()
	if len(evs) == 0 {
		return
	}
	if err := e.st.Tx(ctx, func(tx store.Tx) error { return tx.Emit(evs...) }); err != nil {
		e.log.Warn("route status events", "err", err)
	}
}

func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// samePorts compares port states without the check time and counters, so
// a resync that only moves those emits nothing.
func samePorts(a, b []RoutePort) bool {
	return slices.EqualFunc(a, b, func(x, y RoutePort) bool {
		return x.Kind == y.Kind && x.Port == y.Port && x.State == y.State && x.Message == y.Message && x.Endpoints == y.Endpoints &&
			x.LastError == y.LastError && x.ProxyProtocol == y.ProxyProtocol && slices.Equal(x.ListenAddresses, y.ListenAddresses) &&
			x.Via == y.Via && x.ViaName == y.ViaName && x.Address == y.Address &&
			(x.LastOKAt == nil) == (y.LastOKAt == nil)
	})
}

// RouteErrors is what the routers can't serve of a resource, from the last
// route sync (nil: everything is served, or no sync yet).
func (e *Engine) RouteErrors(resID string) []RouteError {
	e.routes.statusMu.Lock()
	defer e.routes.statusMu.Unlock()
	return e.routes.errors[resID]
}

// RoutePorts is the state of each public TCP/UDP port of a resource that a
// router serves, from the last route sync (nil: none served, or no sync yet).
func (e *Engine) RoutePorts(resID string) []RoutePort {
	e.routes.statusMu.Lock()
	defer e.routes.statusMu.Unlock()
	return slices.Clone(e.routes.ports[resID])
}

// Upstreams are the endpoint addresses behind a port (for a connection test).
func (p RoutePort) Upstreams() []string { return p.upstreams }

// NoReplica: nobody runs behind the port. A closed one says so only here: its
// state is that it is closed, and the service's HTTP addresses still need a replica.
func (p RoutePort) NoReplica() bool {
	return p.State == PortNoReplica || p.State == PortClosed && p.Endpoints == 0
}

// Host is the name people connect to a port by.
func (p RoutePort) Host() string { return p.host }

// RouteSynced reports whether a route sync has run since the server started.
func (e *Engine) RouteSynced() bool {
	e.routes.statusMu.Lock()
	defer e.routes.statusMu.Unlock()
	return e.routes.ports != nil
}

// SyncRoutes runs a route sync now and waits for it (a connection test reads fresh statuses).
func (e *Engine) SyncRoutes(ctx context.Context) error { return e.syncRoutes(ctx, "") }

// RouterFor is the router (ingress instance id) a resource of doc deploys to,
// "" when none is set up (the binding rules of a deployment).
func (e *Engine) RouterFor(ctx context.Context, projectID, envID string, doc *domain.Document, r *domain.Resource) (string, error) {
	if r == nil {
		r = &domain.Resource{}
	}
	b, err := e.bindings(ctx, e.chain(projectID, envID), doc, r)
	return b[KindIngress], err
}
