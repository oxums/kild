package api

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/dns"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Routers on nodes that accept public traffic (D356): starting and removing
// them, the door they reach the server through, and which machines the DNS
// records name. core/deploy/place_routes.go sends them their routes.

const nodeRouter = "n/caddy"

type nodeRouters struct {
	s       *Server
	ctx     context.Context // the server's; set by startNodes
	started time.Time

	mu    sync.Mutex
	state map[string]*routerState
	dns   string // what the DNS records were last made for
}

// routerState is what is known about one node's router since this server started.
type routerState struct {
	asked   bool // what the node runs was read since it connected
	has     bool // it runs a router
	busy    bool
	tried   time.Time
	up      bool      // it has had the newest routes since it connected
	ok      time.Time // when it last had them
	err     string
	leaving time.Time // when it stopped accepting public traffic
}

func newNodeRouters(s *Server) *nodeRouters {
	return &nodeRouters{s: s, started: time.Now(), state: map[string]*routerState{}}
}

func (r *nodeRouters) of(id string) *routerState {
	if r.state[id] == nil {
		r.state[id] = &routerState{}
	}
	return r.state[id]
}

// List never waits for a node: what has to be asked or changed there happens
// beside it, and asks for another sync when it is done.
func (r *nodeRouters) List(context.Context) []deploy.RouterNode {
	if !r.s.nodes.Exists() || r.ctx == nil {
		return nil
	}
	list, known := r.s.nodes.Places()
	if !known {
		return nil
	}
	on := FlagPlacement.On(r.s.cfg, config.Instance)
	now := time.Now()
	var out []deploy.RouterNode
	r.mu.Lock()
	for _, p := range list {
		st := r.of(p.ID)
		if !p.Connected {
			st.asked, st.has, st.up = false, false, false // it may come back without one
		}
		public := on && p.Public
		if public {
			st.leaving = time.Time{}
			out = append(out, deploy.RouterNode{ID: p.ID, Ready: p.Connected && st.has})
		} else if st.leaving.IsZero() {
			st.leaving = now
		}
		// A router that is not wanted any more goes once resolvers have forgotten the node's address.
		drop := !public && st.has && now.Sub(st.leaving) >= 2*placement.SetDNSTTL.Get(r.s.cfg, config.Instance)
		if p.Connected && !st.busy && (!st.asked || public && !st.has || drop) && now.Sub(st.tried) >= placement.SetRecheck.Get(r.s.cfg, config.Instance) {
			st.busy, st.tried = true, now
			r.s.wg.Go(func() { r.tend(r.ctx, p.ID, public, drop) })
		}
	}
	maps.DeleteFunc(r.state, func(id string, _ *routerState) bool {
		return !slices.ContainsFunc(list, func(p nodes.Place) bool { return p.ID == id })
	})
	r.mu.Unlock()
	r.follow()
	return out
}

// tend reads whether a node runs a router, and starts or removes it.
func (r *nodeRouters) tend(ctx context.Context, id string, want, drop bool) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	c := agent.Over(r.s.nodes.Client(id))
	has := false
	list, err := r.s.nodeInstances(ctx, c)
	for _, ci := range list {
		has = has || ci.Name == deploy.RouterInstance && ci.Component == nodeRouter
	}
	switch {
	case err != nil:
	case want && !has:
		if _, err = c.PutComponent(ctx, deploy.RouterInstance, nodeRouter, r.config(ctx)); err == nil {
			has = true
			r.s.log.Info("started the router on a node", "node", r.s.nodes.Name(id))
		}
	case has && drop:
		if err = c.DeleteComponent(ctx, deploy.RouterInstance); err == nil { // its certificates go with it
			has = false
			r.s.log.Info("removed the router from a node that no longer accepts public traffic", "node", r.s.nodes.Name(id))
		}
	}
	r.mu.Lock()
	st := r.of(id)
	was := st.err
	st.busy, st.asked, st.has, st.err = false, err == nil, has, ""
	if err != nil && want {
		st.err = "Its router did not start: " + nodes.Clean(deploy.ConnectMsg(err), 400)
	}
	changed := was != st.err
	r.mu.Unlock()
	if changed {
		r.changed(id)
	}
	if want && has {
		r.s.deploy.ResyncRoutes()
	}
}

// config is what a node's router starts with: the names the server's own serves over plain HTTP. The rest is its defaults, and an admin's to change.
func (r *nodeRouters) config(ctx context.Context) []byte {
	var own struct {
		Plain []string `json:"plainHttpSuffixes,omitempty"`
	}
	r.ownRouter(ctx, &own)
	raw, _ := json.Marshal(own)
	return raw
}

// ownRouter reads the configuration of the server's default router.
func (r *nodeRouters) ownRouter(ctx context.Context, into any) {
	id, err := r.s.deploy.DefaultRouter(ctx)
	if err != nil || id == "" || r.s.host == nil {
		return
	}
	if c, err := r.s.host.Config(ctx, id); err == nil {
		_ = json.Unmarshal(c.Config, into) // what cannot be read keeps the defaults
	}
}

func (r *nodeRouters) changed(id string) {
	r.s.bus.PublishEphemeral(domain.Event{Topic: domain.TopicNodes, Kind: "node.changed", SubjectID: id, Time: time.Now().UTC()})
}

func (r *nodeRouters) Route(ctx context.Context, routed map[string][]string) error {
	return r.s.mesh.Route(ctx, routed)
}

// Doors: one port on the server's address in the network between nodes, the
// image registry's (door below). Without it nodes go to the public address with
// challenges, and what only the server can reach has no way.
func (r *nodeRouters) Doors() (front, challenge string) {
	if at := r.s.mesh.Registry(); at.IsValid() {
		return at.String(), at.String()
	}
	return "", net.JoinHostPort(cmp.Or(config.PublicHost(r.s.cfg), "localhost"), "80")
}

func (r *nodeRouters) Told(node string, statuses []*ingressv1.RouteStatus, certs, err error) {
	text := ""
	if err != nil {
		text = "Its router does not have the newest routes: " + nodes.Clean(deploy.ConnectMsg(err), 400)
	} else {
		n := 0
		for _, st := range statuses {
			if st.State == ingressv1.RouteState_ROUTE_STATE_ERROR {
				if n++; n == 1 {
					text = "Its router cannot serve " + nodes.Clean(st.RouteId, 100) + ": " + nodes.Clean(st.Message, 300)
				}
			}
		}
		if n > 1 {
			text += fmt.Sprintf(" (and %d more)", n-1)
		}
		if n == 0 && certs != nil {
			text = "Its router serves, but gets no new certificates now: " + nodes.Clean(deploy.ConnectMsg(certs), 400)
		}
	}
	r.mu.Lock()
	st := r.of(node)
	changed := st.err != text || st.up != (err == nil)
	st.err, st.up = text, err == nil
	if err == nil {
		st.ok = time.Now()
	} else {
		st.asked = false // it may have lost its router
	}
	r.mu.Unlock()
	if changed {
		r.changed(node)
		r.follow()
	}
}

// outOfService is a Since long past, for a node an admin takes out.
var outOfService = time.Unix(0, 0)

// Machines are the nodes the DNS records should name, and since when each does
// not answer. false until that is known after a start: no record changes before.
func (r *nodeRouters) Machines() ([]dns.Machine, bool) {
	if !r.s.nodes.Exists() || !FlagPlacement.On(r.s.cfg, config.Instance) {
		return nil, true
	}
	list, known := r.s.nodes.Places()
	if !known {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	early := time.Since(r.started) < placement.SetDNSRemoveAfter.Get(r.s.cfg, config.Instance)
	var out []dns.Machine
	for _, p := range list {
		if !p.Public {
			continue
		}
		if p.Draining { // an admin takes it out of service: at once, and the others stay as they are
			out = append(out, dns.Machine{Addresses: p.Addresses, Since: outOfService}) // with its addresses, so they are not taken for the server's
			continue
		}
		st := r.of(p.ID)
		m := dns.Machine{Addresses: p.Addresses}
		switch {
		case p.Connected && st.up:
		case st.ok.IsZero() && early:
			return nil, false
		case p.Connected || st.ok.IsZero(): // it is back, and its router may still send visitors to what was replaced
			m.Since = cmp.Or(st.ok, r.started.Add(-365*24*time.Hour))
		default:
			m.Since = p.Since
			if st.ok.After(m.Since) {
				m.Since = st.ok
			}
		}
		out = append(out, m)
	}
	return out, true
}

// follow has the DNS records made again when the machines they name change.
func (r *nodeRouters) follow() {
	if r.s.dns == nil {
		return
	}
	list, ok := r.Machines()
	key := fmt.Sprint(list) // with since when each is silent: core/dns waits for the rest
	r.mu.Lock()
	changed := ok && r.dns != key
	if ok {
		r.dns = key
	}
	r.mu.Unlock()
	if changed {
		r.s.dns.Poke()
	}
}

// addresses are where visitors reach the nodes that accept public traffic.
func (r *nodeRouters) addresses() []string {
	var out []string
	list, _ := r.Machines()
	for _, m := range list {
		if !m.Since.Equal(outOfService) {
			out = append(out, m.Addresses...)
		}
	}
	return out
}

// up are the nodes whose routers have the newest routes.
func (r *nodeRouters) up() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for id, st := range r.state {
		if st.up {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// firstAddresses are where visitors reach a node: what an admin said, else where
// its connection comes from, which nobody can vouch for over HTTP, and which only the
// tailnet reaches over Tailscale.
func firstAddresses(n *nodes.Node) []string {
	if len(n.PublicAddresses) == 0 && n.Address != "" && n.Via != link.ViaHTTP && n.Via != link.ViaTailscale {
		return []string{n.Address}
	}
	return n.PublicAddresses
}

// routerServes keeps a node's router from writing access logs of services it does not serve.
func (s *Server) routerServes(router, route, deployment string) bool {
	node, _, ok := deploy.ParseAgentID(router)
	return !ok || node == "" || s.deploy.RouterServes(route, deployment)
}

// Warnings are what a node's page says about its router.
func (r *nodeRouters) Warnings(id string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.state[id]; st != nil && st.err != "" && st.leaving.IsZero() {
		return []string{st.err}
	}
	return nil
}

// Check says what a node's router does, and what is left to do for its address.
func (r *nodeRouters) Check(id string, public bool, addresses []string) (nodes.Check, bool) {
	if !public {
		return nodes.Check{}, false
	}
	r.mu.Lock()
	st := *r.of(id)
	r.mu.Unlock()
	c := nodes.Check{Step: "network", Name: "public traffic", OK: st.up}
	where := strings.Join(addresses, ", ")
	switch {
	case !st.up:
		c.Fix = cmp.Or(st.err, "Its router is being set up")
	case where == "":
		c.OK, c.Fix = false, "Kild does not know which address visitors reach this node at. Give it one: kild nodes set "+r.s.nodes.Name(id)+" --address <public IP>"
	case dns.SetAutoZone.Get(r.s.cfg, config.Instance) == "":
		c.Detail = "Its router serves every public domain. Kild's automatic domains are in no DNS zone it can change, so add " + where + " to their records at your DNS provider, or connect the provider (Settings, Domains and DNS)"
	default:
		c.Detail = "Its router serves every public domain, and Kild's DNS records name " + where
	}
	return c, true
}

// door lets the routers on nodes through to the server on the port nodes pull
// images from: with what only the server can reach, and with a CA's challenges.
// WireGuard vouches for the address a request comes from.
func (r *nodeRouters) door(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		front := req.Header.Get(router.FrontHeader) != ""
		if !front && !strings.HasPrefix(req.URL.Path, "/.well-known/acme-challenge/") {
			next.ServeHTTP(w, req)
			return
		}
		if !r.isRouter(req.RemoteAddr) {
			http.Error(w, "Kild: only nodes that accept public traffic may ask for this. Turn it on for this one: kild nodes set <node> --public", http.StatusForbidden)
			return
		}
		if front {
			r.s.deploy.Front().ServeHTTP(w, req)
			return
		}
		own := struct {
			Port int    `json:"httpPort"`
			Bind string `json:"bindHost"`
		}{Port: 80}
		r.ownRouter(req.Context(), &own)
		host := own.Bind
		if ip, err := netip.ParseAddr(host); err != nil || ip.IsUnspecified() {
			host = "127.0.0.1"
		}
		(&httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(&url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(own.Port))})
			p.Out.Host = p.In.Host
		}, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			r.s.log.Warn("passing a certificate challenge from a node to the server's router", "host", req.Host, "err", err)
			w.WriteHeader(http.StatusBadGateway)
		}}).ServeHTTP(w, req)
	})
}

func (r *nodeRouters) isRouter(remote string) bool {
	at, err := netip.ParseAddrPort(remote)
	if err != nil || !FlagPlacement.On(r.s.cfg, config.Instance) {
		return false
	}
	list, _ := r.s.nodes.Places()
	return slices.ContainsFunc(list, func(p nodes.Place) bool { return p.Public && r.s.mesh.Address(p.ID) == at.Addr().Unmap() })
}
