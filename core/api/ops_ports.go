package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/netx"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Public TCP and UDP ports (docs/06 "TCP and UDP ports"): a service's
// domains list may hold {kind: tcp|udp, port, publicPort, proxyProtocol, closed}.
// The server owns the public port: it is picked from the pool
// (ui.forms.domains.tcp_port_min … tcp_port_max) when the client sends none,
// kept when the service already has it (sticky), and refused when another
// service of the instance uses it in the same protocol, or another program
// on this host listens on it (on IPv4 or IPv6). Staging also refuses more
// ports than ui.forms.domains.max_tcp, PROXY protocol on UDP, and a port the
// service's router can't proxy (l4_tcp / l4_udp capabilities). Applying a
// revision checks again that no other environment took the port meanwhile.
//
// Each served port has a state (deploy.RoutePort, D98), in the resource view
// (routePorts) and at GET /v1/resources/{id}/ports; POST …/ports/test syncs
// the routes and connects to the port and to the app behind it.

var (
	setPortHostCheck = config.NewBool("net.ports.check_host", true,
		config.Desc("Check public ports on this host", "Before a public TCP or UDP port is given to a service, make sure no other program on this host listens on it. Turn off when routers run on other machines."),
		config.IsAdvanced())
	setPortTestTimeout = config.NewDuration("net.ports.test_timeout", 3*time.Second,
		config.Desc("Connection test timeout", "How long Test connection waits for each address (the public port on 127.0.0.1 and ::1, and each replica) before it calls it unreachable."),
		config.UnitOf("ms"), config.Range(200, 60_000), config.IsAdvanced())
)

type portKey struct {
	proto string
	port  int
}

type portOwner struct{ id, name string }

// portsOf lists the public TCP/UDP ports a document gives out, with their owner.
func portsOf(doc *domain.Document, add func(portKey, portOwner)) {
	if doc == nil {
		return
	}
	for rid, r := range doc.Resources {
		if r == nil {
			continue
		}
		list, _ := specOf(r).Config["domains"].([]any)
		for _, raw := range list {
			m, _ := raw.(map[string]any)
			kind, _ := m["kind"].(string)
			if pp := int(cfgNum(m, "publicPort")); (kind == "tcp" || kind == "udp") && pp > 0 {
				add(portKey{kind, pp}, portOwner{rid, r.Name})
			}
		}
	}
}

// usedPorts lists the public ports every other environment's head revision
// (and draft, when given) gives out, by owner resource.
func (s *Server) usedPorts(ctx context.Context, tx store.Ops, envID string, draft *domain.Document) (map[portKey]portOwner, error) {
	used := map[portKey]portOwner{}
	add := func(k portKey, o portOwner) { used[k] = o }
	heads, _, err := otherHeads(ctx, tx, envID)
	if err != nil {
		return nil, err
	}
	for _, h := range heads {
		portsOf(h.Document, add)
	}
	portsOf(draft, add)
	return used, nil
}

// otherHeads is the head revision of every environment of the instance but
// envID, by environment id, with the environments themselves (three queries).
func otherHeads(ctx context.Context, ops store.Ops, envID string) (map[string]*domain.Revision, map[string]*domain.Environment, error) {
	var projects []string
	for page := (store.Page{Limit: 500}); ; {
		list, err := ops.ListProjects(ctx, store.ProjectFilter{}, page)
		if err != nil {
			return nil, nil, err
		}
		for _, p := range list.Items {
			projects = append(projects, p.ID)
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	envs := map[string]*domain.Environment{}
	if len(projects) == 0 {
		return nil, envs, nil
	}
	list, err := ops.ListEnvironments(ctx, projects...)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0, len(list))
	for _, e := range list {
		envs[e.ID] = e
		if e.ID != envID {
			ids = append(ids, e.ID)
		}
	}
	heads, err := ops.HeadDocuments(ctx, ids)
	return heads, envs, err
}

// hostFree reports whether nothing on this host listens on the port, on
// IPv4 or IPv6: the two sockets the router opens (netx), then one dual-stack
// socket, because on Windows a dual-stack holder doesn't block the split binds.
func hostFree(proto string, port int) bool {
	addr := net.JoinHostPort("", strconv.Itoa(port))
	if proto == "udp" {
		pcs, err := netx.ListenPacket("udp", addr)
		for _, c := range pcs {
			_ = c.Close()
		}
		if err != nil {
			return false
		}
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return false
		}
		_ = pc.Close()
		return true
	}
	for _, listen := range []func(string, string) (net.Listener, error){netx.Listen, net.Listen} {
		l, err := listen("tcp", addr)
		if err != nil {
			return false
		}
		_ = l.Close()
	}
	return true
}

func envChain(e *domain.Environment) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: e.ProjectID}, {Scope: config.ScopeEnvironment, ID: e.ID}}
}

// preparePorts fills and checks the public ports of a domains edit in rp.Config.
// fillGeneratedHosts gives each generated domain staged with no host one, as
// Generate domain in Settings › Networking does: <name>-<random>.<base>,
// unique within the service. The base is its publisher's (D126): the domain's
// via (router, an n/cf with a wildcard or an n/ts), else net.publish.via;
// the router's is ui.forms.domains.base. So an API client or the assistant
// stages {"kind": "generated"} (or {"kind": "generated", "via": "<id>"}) and
// reads the host back from the draft. With no router base the domain is left
// waiting, as the Domains settings show it; a via that can't make names is
// refused with what to fix.
func (s *Server) fillGeneratedHosts(ctx context.Context, e *domain.Environment, name string, cfg map[string]any) error {
	list, ok := cfg["domains"].([]any)
	if !ok {
		return nil
	}
	var todo []map[string]any
	taken := map[string]bool{}
	for _, raw := range list {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if h, _ := m["host"].(string); h != "" {
			taken[h] = true
		} else if m["kind"] == "generated" {
			todo = append(todo, m)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	chain := s.edge.Chain(ctx, e.ProjectID, e.ID)
	suffix := config.UIDomainsSuffix.Get(s.cfg, chain)
	for _, m := range todo {
		via, _ := m["via"].(string)
		explicit := via != ""
		if !explicit {
			via = deploy.DefaultVia(s.cfg, chain, "services")
		}
		p, err := s.deploy.PublishTarget(ctx, chain, via)
		if err != nil {
			var pe *deploy.PublishError
			if explicit || !errors.As(err, &pe) {
				return publishProblem(err)
			}
			// The default can't make names now: the router's, as before D126.
			p = deploy.Publisher{Via: deploy.PublishRouter, Base: strings.Trim(strings.TrimSpace(config.UIDomainsBase.Get(s.cfg, chain)), ".")}
		}
		if p.Base == "" {
			continue
		}
		h := ""
		for n := 0; n < 8 && (h == "" || taken[h]); n++ {
			h = generatedHost(name, p.Base, suffix, strconv.FormatUint(rand.Uint64(), 36)) // random, like the dashboard's button
		}
		h = uniqueHost(h, taken)
		taken[h] = true
		m["host"], m["via"] = h, p.Via
	}
	return nil
}

// publishProblem turns a publisher error into the API's problem.
func publishProblem(err error) error {
	var pe *deploy.PublishError
	if errors.As(err, &pe) {
		return problem(http.StatusConflict, pe.Code, "Can't make a name there", pe.Msg)
	}
	return err
}

func (s *Server) preparePorts(ctx context.Context, tx store.Tx, e *domain.Environment, draft *domain.Document, id string, rp *ResourcePatch) error {
	list, ok := rp.Config["domains"].([]any)
	if !ok {
		return nil
	}
	var mine []map[string]any
	for _, raw := range list {
		if m, ok := raw.(map[string]any); ok {
			if k, _ := m["kind"].(string); k == "tcp" || k == "udp" {
				mine = append(mine, m)
			}
		}
	}
	if len(mine) == 0 {
		return nil
	}
	chain := envChain(e)
	if limit := config.UIDomainsMaxTCP.Get(s.cfg, chain); len(mine) > limit {
		return problem(http.StatusUnprocessableEntity, "too_many_ports", "Too many public ports",
			fmt.Sprintf("This service would have %d public TCP/UDP ports; the limit is %d (TCP and UDP together). Remove one, or raise the limit: `kild config set ui.forms.domains.max_tcp %d` (Settings › Networking › TCP/UDP ports per service).",
				len(mine), limit, len(mine)))
	}
	for _, m := range mine {
		if pp, _ := m["proxyProtocol"].(bool); pp && m["kind"] == "udp" {
			return problem(http.StatusUnprocessableEntity, "proxy_protocol_udp", "PROXY protocol is for TCP",
				"A UDP port can't send the PROXY protocol header (Kild sends it at the start of a TCP connection; UDP has none). Turn proxyProtocol off for this UDP port.")
		}
		if shut, _ := m["closed"].(bool); shut && m["kind"] == "udp" {
			return problem(http.StatusUnprocessableEntity, "closed_udp", "Only a TCP port can be closed",
				"A closed port is reached through the service's HTTP addresses, and those carry TCP only: closed, this UDP port would reach nobody. Leave `closed` out, or delete the UDP port.")
		}
	}
	if err := s.checkRouterL4(ctx, e, draft, id, mine); err != nil {
		return err
	}
	used, err := s.usedPorts(ctx, tx, e.ID, draft)
	if err != nil {
		return err
	}
	had := map[portKey]bool{} // this service's ports already: sticky, not re-checked on the host
	for k, o := range used {
		if o.id == id {
			had[k] = true
			delete(used, k)
		}
	}
	lo, hi := config.UIDomainsTCPMin.Get(s.cfg, chain), config.UIDomainsTCPMax.Get(s.cfg, chain)
	hi = max(hi, lo)
	checkHost := setPortHostCheck.Get(s.cfg, config.Instance)
	free := func(k portKey) bool {
		_, taken := used[k]
		return !taken && (had[k] || !checkHost || hostFree(k.proto, k.port))
	}
	prev := map[portKey][]int{} // (kind, inner port) → the public ports it has now: an edit without publicPort keeps them
	if r := draft.Resources[id]; r != nil {
		list, _ := specOf(r).Config["domains"].([]any)
		for _, raw := range list {
			m, _ := raw.(map[string]any)
			kind, _ := m["kind"].(string)
			if pp := int(cfgNum(m, "publicPort")); pp > 0 {
				k := portKey{kind, int(cfgNum(m, "port"))}
				prev[k] = append(prev[k], pp)
			}
		}
	}
	for _, m := range mine {
		kind, _ := m["kind"].(string)
		inner := int(cfgNum(m, "port"))
		if inner < 1 || inner > 65535 {
			return fmt.Errorf("%w: a %s port needs the port inside the service (1–65535)", store.ErrInvalid, kind)
		}
		k := portKey{kind, int(cfgNum(m, "publicPort"))}
		for _, pp := range prev[portKey{kind, inner}] {
			if k.port == 0 && free(portKey{kind, pp}) {
				k.port = pp
				m["publicPort"] = pp
			}
		}
		if k.port == 0 {
			for try := 0; try < 200; try++ {
				if c := (portKey{kind, lo + rand.IntN(hi-lo+1)}); free(c) { //nolint:gosec // not security sensitive
					k = c
					break
				}
			}
			if k.port == 0 {
				return problem(http.StatusConflict, "ports_exhausted", "No free public port",
					fmt.Sprintf("Every %s port between %d and %d is taken. Widen the range (`kild config set ui.forms.domains.tcp_port_max %d`) or remove unused ports.", kind, lo, hi, min(hi+10000, 65535)))
			}
			m["publicPort"] = k.port
		} else if !free(k) {
			if o, ok := used[k]; ok {
				name := o.name
				if r := draft.Resources[o.id]; r != nil {
					name = r.Name
				}
				return problem(http.StatusConflict, "port_taken", "Public port taken",
					fmt.Sprintf("%s port %d is already published by “%s”. Leave publicPort empty to get a free one, or pick another.", kind, k.port, firstNonEmpty(name, o.id)))
			}
			flag := map[string]string{"tcp": "-ltnp", "udp": "-lunp"}[kind]
			return problem(http.StatusConflict, "port_in_use", "Port in use on this host",
				fmt.Sprintf("Another program on this host listens on %s port %d (find it with `sudo ss %s 'sport = :%d'`). Leave publicPort empty to get a free one.", kind, k.port, flag, k.port))
		}
		used[k] = portOwner{id: id}
	}
	return nil
}

// checkRouterL4 refuses a TCP or UDP port the service's router can't proxy
// (its l4_tcp / l4_udp capabilities): it would never open. A router that
// can't be asked now (stopped) is not held against the change.
func (s *Server) checkRouterL4(ctx context.Context, e *domain.Environment, draft *domain.Document, id string, mine []map[string]any) error {
	if s.deploy == nil {
		return nil
	}
	rid, err := s.deploy.RouterFor(ctx, e.ProjectID, e.ID, draft, draft.Resources[id])
	if err != nil || rid == "" {
		return nil //nolint:nilerr // no router yet: the deployment explains that
	}
	c, err := s.deploy.Components().Ingress(rid)
	if err != nil {
		return nil //nolint:nilerr // not running: can't tell
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	res, err := c.GetCapabilities(cctx, connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
	if err != nil {
		return nil //nolint:nilerr // can't tell
	}
	caps := res.Msg.GetCapabilities()
	name := rid
	if insts, err := s.deploy.Components().Instances(ctx, deploy.KindIngress); err == nil {
		for _, in := range insts {
			if in.ID == rid {
				name = fmt.Sprintf("%s (%s)", firstNonEmpty(in.Name, rid), in.Component)
			}
		}
	}
	for _, m := range mine {
		kind, _ := m["kind"].(string)
		if (kind == "tcp" && caps.GetL4Tcp()) || (kind == "udp" && caps.GetL4Udp()) {
			continue
		}
		up := strings.ToUpper(kind)
		return problem(http.StatusUnprocessableEntity, "router_no_"+kind, "This router can't proxy "+up,
			fmt.Sprintf("The service's router, %s, does not proxy %s ports, so this port would never open. Bind the service to a router that does (n/caddy proxies TCP and UDP): "+
				"the service's Settings › Components › Router, or make n/caddy the default router in Settings › Components. Or remove the %s port.", name, up, up))
	}
	return nil
}

// checkPortsAtDeploy refuses applying a document whose new public ports (not
// in prev, the head it replaces) another environment's head has (two drafts
// staged the same port; the first applied keeps it).
func (s *Server) checkPortsAtDeploy(ctx context.Context, tx store.Ops, e *domain.Environment, prev, doc *domain.Document) error {
	had := map[portKey]bool{}
	portsOf(prev, func(k portKey, _ portOwner) { had[k] = true })
	mine := map[portKey]portOwner{}
	portsOf(doc, func(k portKey, o portOwner) {
		if !had[k] {
			mine[k] = o
		}
	})
	if len(mine) == 0 {
		return nil
	}
	used, err := s.usedPorts(ctx, tx, e.ID, nil)
	if err != nil {
		return err
	}
	keys := make([]portKey, 0, len(mine))
	for k := range mine {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b portKey) int {
		return strings.Compare(a.proto+strconv.Itoa(a.port), b.proto+strconv.Itoa(b.port))
	})
	for _, k := range keys {
		if o, ok := used[k]; ok {
			return problem(http.StatusConflict, "port_taken", "Public port taken",
				fmt.Sprintf("“%s” in %s publishes %s port %d, which “%s” in another environment has already. "+
					"Give “%s” another port, then apply: in its Settings › Networking, delete the port and add it again (Kild picks a free one), or change publicPort in the project file.",
					mine[k].name, e.Name, k.proto, k.port, firstNonEmpty(o.name, o.id), mine[k].name))
		}
	}
	return nil
}

// ---- port states and the connection test ----

// PortCheck is one step of a connection test.
type PortCheck struct {
	Name   string `json:"name" doc:"What was tried, e.g. \"The router answers on 127.0.0.1:28221\"."`
	Result string `json:"result" enum:"ok,failed,skipped"`
	Detail string `json:"detail,omitempty" doc:"Why it failed or was skipped, and the fix."`
}

// PortTest is the outcome of a connection test of a public port.
type PortTest struct {
	Kind    string            `json:"kind" enum:"tcp,udp"`
	Port    int               `json:"port"`
	State   string            `json:"state" enum:"listening,no_replica,asleep,starting,refusing,proxied,closed,error,not_running" doc:"The port's state after a fresh route sync (deploy.RoutePort.state); not_running: no running deployment has this port."`
	Message string            `json:"message" doc:"What is happening, why, and how to fix it."`
	Checks  []PortCheck       `json:"checks"`
	Hints   []string          `json:"hints,omitempty" doc:"How to reach the port from elsewhere (WSL, firewalls)."`
	Status  *deploy.RoutePort `json:"status,omitempty"`
	At      time.Time         `json:"at"`
}

// portHints are the notes for reaching a port from outside this host.
func portHints(kind string, port int) []string {
	var out []string
	if mode, ip, ok := doctor.WSLNetworking(); ok {
		switch {
		case mode == "mirrored":
		case kind == "udp":
			at := "the distro's address (`hostname -I` in WSL)"
			if ip != "" {
				at = net.JoinHostPort(ip, strconv.Itoa(port))
			}
			out = append(out, fmt.Sprintf("Kild runs in WSL with NAT networking, which forwards only TCP to Windows' localhost: from Windows, this UDP port answers at %s, not at localhost (the address changes when WSL restarts). "+
				"To use localhost, switch WSL to mirrored networking. %s.", at, doctor.WSLFix))
		default:
			out = append(out, "Kild runs in WSL with NAT networking: Windows reaches TCP ports at localhost (127.0.0.1 and ::1). Other machines can't, unless you forward the port on Windows (`netsh interface portproxy`) or switch WSL to mirrored networking.")
		}
	}
	out = append(out, fmt.Sprintf("From another machine: the host's firewall and any cloud security group must let %s port %d in (ufw: `sudo ufw allow %d/%s`).", strings.ToUpper(kind), port, port, kind))
	return out
}

func dialCheck(ctx context.Context, name, addr string, timeout time.Duration) PortCheck {
	d := net.Dialer{Timeout: timeout}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return PortCheck{Name: name, Result: "failed", Detail: err.Error()}
	}
	_ = c.Close()
	return PortCheck{Name: name, Result: "ok"}
}

// testPort syncs the routes, then connects to the public port (on this
// host's loopback, both families) and to each replica behind it.
func (s *Server) testPort(ctx context.Context, e *domain.Environment, head *domain.Revision, id, kind string, port int) PortTest {
	out := PortTest{Kind: kind, Port: port, At: time.Now().UTC(), Hints: portHints(kind, port)}
	sync := func() error {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return s.deploy.SyncRoutes(ctx)
	}
	if err := sync(); err != nil {
		out.Checks = append(out.Checks, PortCheck{Name: "Route sync", Result: "failed", Detail: err.Error()})
	}
	find := func() (st *deploy.RoutePort) {
		for _, p := range s.deploy.RoutePorts(id) {
			if p.Kind == kind && p.Port == port {
				st = &p
			}
		}
		return st
	}
	st := find()
	if st == nil {
		out.State = "not_running"
		inHead := false
		if head != nil {
			portsOf(&domain.Document{Resources: map[string]*domain.Resource{id: head.Document.Resources[id]}}, func(k portKey, _ portOwner) {
				inHead = inHead || k == portKey{kind, port}
			})
		}
		if inHead {
			out.Message = fmt.Sprintf("%s port %d is not open: no deployment of this service is running (it is building, failed, crashed or was stopped). A port opens once a deployment serves: check the service's Deployments.", strings.ToUpper(kind), port)
		} else {
			out.Message = fmt.Sprintf("%s port %d is not open yet: it is staged but not deployed. Apply and deploy the change to open it.", strings.ToUpper(kind), port)
		}
		return out
	}
	timeout := setPortTestTimeout.Get(s.cfg, config.Instance)
	nctx, cancel := context.WithTimeout(ctx, timeout)
	proxied, checked, err := s.deploy.CheckPortName(nctx, st.Host())
	cancel()
	if checked {
		out.Checks = append(out.Checks, nameStep(st.Host(), proxied, err))
	}
	if proxied != (st.State == deploy.PortProxied) { // its record changed since the last look
		_ = sync()
		st = cmp.Or(find(), st)
	}
	out.Status, out.State, out.Message = st, st.State, st.Message
	if st.State == deploy.PortClosed {
		out.Hints = nil // about letting people in
	}
	if kind == "tcp" && setPortHostCheck.Get(s.cfg, config.Instance) && st.State != deploy.PortError && st.State != deploy.PortClosed {
		for _, h := range []string{"127.0.0.1", "::1"} {
			addr := net.JoinHostPort(h, strconv.Itoa(port))
			if h == "::1" && !netx.HasIPv6() {
				out.Checks = append(out.Checks, PortCheck{Name: "The router answers on " + addr, Result: "skipped", Detail: "IPv6 is off on this host."})
				continue
			}
			c := dialCheck(ctx, "The router answers on "+addr, addr, timeout)
			if c.Result == "failed" {
				c.Detail += ". The router should listen on every address: check its listen address (Settings › Components › n/caddy › Listen address, empty for all)."
			}
			out.Checks = append(out.Checks, c)
		}
	}
	ups := st.Upstreams()
	switch {
	case kind == "udp":
		out.Checks = append(out.Checks, PortCheck{Name: "The app answers", Result: "skipped",
			Detail: "UDP has no handshake, so Kild can't tell whether the app listens without speaking its protocol. Connect a real client: the port's counters and last reply show whether the app answers."})
	case len(ups) == 0:
		out.Checks = append(out.Checks, PortCheck{Name: "The app answers", Result: "failed", Detail: "No running replica behind the port."})
	default:
		refused := 0
		for _, a := range ups {
			c := dialCheck(ctx, "The app answers at "+a, a, timeout)
			if c.Result == "failed" {
				refused++
				_, p, _ := net.SplitHostPort(a)
				c.Detail += fmt.Sprintf(". The app must listen on port %s on 0.0.0.0 (all interfaces), not 127.0.0.1; if it is still starting, try again in a moment.", p)
			}
			out.Checks = append(out.Checks, c)
		}
		if refused == len(ups) && out.State == deploy.PortListening {
			out.State = deploy.PortRefusing
			out.Message = fmt.Sprintf("The router listens on TCP port %d, but no replica accepted a connection just now. Make sure the app listens on its port on 0.0.0.0, not 127.0.0.1.", port)
		}
	}
	return out
}

// nameStep is the step of a connection test about the name people connect by.
func nameStep(host string, proxied bool, err error) PortCheck {
	c := PortCheck{Name: host + " leads past Cloudflare's proxy", Result: "ok"}
	switch {
	case errors.Is(err, deploy.ErrNoRecord):
		c = PortCheck{Name: host + " has a DNS record", Result: "failed", Detail: "It has none, so nobody can connect by this name. Add an A record for it with this server's IP address (at Cloudflare: DNS only, the grey cloud)."}
	case err != nil:
		c.Result, c.Detail = "skipped", fmt.Sprintf("The name could not be looked up (%v). Check this server's DNS, then test again.", err)
	case proxied:
		c.Result, c.Detail = "failed", "It leads to Cloudflare's proxy (the orange cloud) or a tunnel, which carry websites only."
	}
	return c
}

func (s *Server) registerPorts() {
	tags := []string{"Networking"}
	type portsOut struct {
		Body struct {
			Synced bool               `json:"synced" doc:"A route sync has run since the server started; false: states are not known yet."`
			Items  []deploy.RoutePort `json:"items" doc:"The service's public TCP/UDP ports a running deployment serves. A port of its settings that is missing is not deployed or not running."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-resource-ports", Method: http.MethodGet, Path: "/v1/resources/{id}/ports", Tags: tags,
		Summary:     "States of a service's public TCP and UDP ports",
		Description: "Listening, no running replica, asleep (UDP), starting (the app does not listen yet), the app not answering, its name behind Cloudflare's proxy, closed on purpose, or an error, with what the router saw. Live: routes.status events on the environment's topic."},
		func(ctx context.Context, in *resourceIn) (*portsOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, _, err := s.resource(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			out := &portsOut{}
			out.Body.Synced, out.Body.Items = s.deploy.RouteSynced(), orEmpty(s.deploy.RoutePorts(in.ID))
			return out, nil
		})
	type testIn struct {
		ID   string `path:"id" doc:"Resource id."`
		Kind string `path:"kind" enum:"tcp,udp"`
		Port int    `path:"port" minimum:"1" maximum:"65535" doc:"The public port."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "test-resource-port", Method: http.MethodPost, Path: "/v1/resources/{id}/ports/{kind}/{port}/test", Tags: tags,
		Summary: "Test a public TCP or UDP port",
		Description: "Syncs the routes, then connects to the public port on this host (127.0.0.1 and ::1) and to each replica behind it, and says what works, what doesn't and how to fix it. " +
			"UDP ports report the router's state only (UDP has no handshake)."},
		func(ctx context.Context, in *testIn) (*struct{ Body PortTest }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, head, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body PortTest }{s.testPort(ctx, e, head, in.ID, in.Kind, in.Port)}, nil
		})
}
