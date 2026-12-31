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

// portsOf lists the public TCP/UDP ports a document gives out, with their owner.
func portsOf(doc *domain.Document, env string, add func(portKey, hostOwner)) {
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
				add(portKey{kind, pp}, hostOwner{env: env, id: rid, name: r.Name})
			}
		}
	}
}

// usedPorts lists the public ports every other environment's head revision
// (and draft, when given) and rollbacks give out, by owner. skip: see addOlder.
func (s *Server) usedPorts(ctx context.Context, tx store.Ops, envID string, draft *domain.Document, skip func(portKey, hostOwner) bool) (map[portKey]hostOwner, map[string]*domain.Environment, error) {
	used := map[portKey]hostOwner{}
	add := func(k portKey, o hostOwner) { used[k] = o }
	heads, envs, err := otherHeads(ctx, tx, envID)
	if err != nil {
		return nil, nil, err
	}
	for env, h := range heads {
		portsOf(h.Document, env, add)
	}
	portsOf(draft, envID, add)
	return used, envs, addOlder(ctx, tx, used, envID, skip, portsOf)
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
	taken := map[string]bool{s.dashboardHost(): true}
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
	was := viasOf(draft.Resources[id])           // which server its ports open on now
	if err := s.setVias(mine, was); err != nil { // ops_ports_via.go, D436
		return err
	}
	here := slices.DeleteFunc(slices.Clone(mine), func(m map[string]any) bool { return m["via"] != nil })
	if err := s.checkRouterL4(ctx, e, draft, id, here); err != nil {
		return err
	}
	used, envs, err := s.usedPorts(ctx, tx, e.ID, draft, atApply)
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
	checkHost, open := setPortHostCheck.Get(s.cfg, config.Instance), s.openHere(id)
	free := func(k portKey, m map[string]any) bool {
		_, taken := used[k]
		sticky := had[k] && (was[k] == "" || open[k]) // one that comes back from another server may have been taken here meanwhile
		return !taken && (m["via"] != nil || sticky || !checkHost || hostFree(k.proto, k.port))
	}
	name := id
	if r := draft.Resources[id]; r != nil {
		name = r.Name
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
			if k.port == 0 && free(portKey{kind, pp}, m) {
				k.port = pp
				m["publicPort"] = pp
			}
		}
		if k.port == 0 {
			for try := 0; try < 200; try++ {
				if c := (portKey{kind, lo + rand.IntN(hi-lo+1)}); free(c, m) { //nolint:gosec // not security sensitive
					k = c
					break
				}
			}
			if k.port == 0 {
				return problem(http.StatusConflict, "ports_exhausted", "No free public port",
					fmt.Sprintf("Every %s port between %d and %d is taken. Widen the range (`kild config set ui.forms.domains.tcp_port_max %d`) or remove unused ports.", kind, lo, hi, min(hi+10000, 65535)))
			}
			m["publicPort"] = k.port
		} else if !free(k, m) {
			if o, ok := used[k]; ok {
				return problem(http.StatusConflict, "port_taken", "Public port taken",
					fmt.Sprintf("%s port %d is already published by %s. Leave publicPort empty to get a free one, or pick another.", kind, k.port, ownerWords(o, e, envs)))
			}
			flag := map[string]string{"tcp": "-ltnp", "udp": "-lunp"}[kind]
			return problem(http.StatusConflict, "port_in_use", "Port in use on this host",
				fmt.Sprintf("Another program on this host listens on %s port %d (find it with `sudo ss %s 'sport = :%d'`). Leave publicPort empty to get a free one.", kind, k.port, flag, k.port))
		}
		used[k] = hostOwner{env: e.ID, id: id, name: name}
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

// checkPortsAtDeploy refuses applying a document in which a resource has a public
// port that it does not have in prev, the head it replaces, and that another
// environment's head has (two drafts staged the same port; the first applied
// keeps it), or a rollback brought back (addOlder), or another of its resources has.
func (s *Server) checkPortsAtDeploy(ctx context.Context, tx store.Ops, e *domain.Environment, prev, doc *domain.Document) error {
	type owned struct {
		portKey
		id string
	}
	had := map[owned]bool{}
	portsOf(prev, e.ID, func(k portKey, o hostOwner) { had[owned{k, o.id}] = true })
	mine, all := map[portKey]hostOwner{}, map[portKey][]hostOwner{}
	portsOf(doc, e.ID, func(k portKey, o hostOwner) {
		all[k] = append(all[k], o)
		if !had[owned{k, o.id}] {
			mine[k] = o
		}
	})
	if len(mine) == 0 {
		return nil
	}
	used, envs, err := s.usedPorts(ctx, tx, e.ID, nil, func(k portKey, o hostOwner) bool { return had[owned{k, o.id}] || mine[k].id == o.id })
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
		if i := slices.IndexFunc(all[k], func(o hostOwner) bool { return o.id != mine[k].id }); i >= 0 {
			return problem(http.StatusConflict, "port_taken", "Public port used twice",
				fmt.Sprintf("“%s” and “%s” in %s would both publish %s port %d, and a port leads to one service only. "+
					"Give “%s” another port (its Settings › Networking, or publicPort in the project file), then apply.", mine[k].name, all[k][i].name, e.Name, k.proto, k.port, mine[k].name))
		}
		if o, ok := used[k]; ok {
			return problem(http.StatusConflict, "port_taken", "Public port taken",
				fmt.Sprintf("“%s” in %s publishes %s port %d, which %s has already. "+
					"Give “%s” another port, then apply: in its Settings › Networking, delete the port and add it again (Kild picks a free one), or change publicPort in the project file.",
					mine[k].name, e.Name, k.proto, k.port, ownerWords(o, e, envs), mine[k].name))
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
	State   string            `json:"state" enum:"listening,no_replica,asleep,starting,refusing,proxied,unreachable,closed,error,not_running" doc:"The port's state after a fresh route sync (deploy.RoutePort.state); not_running: no running deployment has this port."`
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
// host's loopback, both families, unless another server carries it), has another
// server try it from outside, and connects to each replica behind it. try: false
// for people who may only look, who see what the last check from outside found.
func (s *Server) testPort(ctx context.Context, e *domain.Environment, head *domain.Revision, id, kind string, port int, try bool) PortTest {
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
			portsOf(&domain.Document{Resources: map[string]*domain.Resource{id: head.Document.Resources[id]}}, "", func(k portKey, _ hostOwner) {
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
		ip := "this server's IP address"
		if st.Via != "" {
			ip = "the public IP address of " + st.ViaName
		}
		out.Checks = append(out.Checks, nameStep(st.Host(), ip, proxied, err))
	}
	if proxied != (st.State == deploy.PortProxied) { // its record changed since the last look
		_ = sync()
		st = cmp.Or(find(), st)
	}
	out.Status, out.State, out.Message = st, st.State, st.Message
	if st.State == deploy.PortClosed || st.Via != "" {
		out.Hints = nil // about letting people in here
	}
	way := PortCheck{}
	switch {
	case st.State == deploy.PortUnreachable && st.AppState == "": // the server it goes through does nothing for it now
		out.Checks = append(out.Checks, PortCheck{Name: st.ViaName + " carries the port", Result: "failed", Detail: st.Message})
	case st.State != deploy.PortError && st.State != deploy.PortClosed:
		if st.State != deploy.PortProxied {
			seen := s.probes.outsideSteps(ctx, *st, try)
			out.Checks = append(out.Checks, seen...)
			failed := slices.IndexFunc(seen, func(c PortCheck) bool { return c.Result == "failed" })
			switch reached := slices.ContainsFunc(seen, func(c PortCheck) bool { return c.Result == "ok" }); {
			case !try:
			case reached && st.State == deploy.PortUnreachable: // somebody let people in since the last check
				_ = sync()
				st = cmp.Or(find(), st)
				out.Status, out.State, out.Message = st, st.State, st.Message
			case !reached && failed >= 0:
				out.State, out.Message = deploy.PortUnreachable, seen[failed].Detail
			}
		}
		if st.Via != "" {
			way = wayStep(st)
			out.Checks = append(out.Checks, way)
		}
	}
	if kind == "tcp" && st.Via == "" && setPortHostCheck.Get(s.cfg, config.Instance) && st.State != deploy.PortError && st.State != deploy.PortClosed {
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
		if refused == len(ups) && out.State == deploy.PortListening && way.Result != "ok" { // the server that carries it may get there when this one does not
			router := "The router"
			if st.Via != "" {
				router += " of " + st.ViaName
			}
			out.State = deploy.PortRefusing
			out.Message = fmt.Sprintf("%s listens on TCP port %d, but no replica accepted a connection just now. Make sure the app listens on its port on 0.0.0.0, not 127.0.0.1.", router, port)
		}
	}
	return out
}

// wayStep is the step of a connection test about the way from the server that carries a port to the app.
func wayStep(st *deploy.RoutePort) PortCheck {
	c := PortCheck{Name: st.ViaName + " gets to the app", Result: "ok"}
	switch {
	case st.State == deploy.PortNoReplica || st.State == deploy.PortAsleep:
		c.Result, c.Detail = "failed", "It has no running replica to send connections to."
	case st.Endpoints == 0:
		c.Result, c.Detail = "skipped", "It has not said yet what it sends connections to. Test again in a moment."
	case st.LastErrorAt != nil && (st.LastOKAt == nil || st.LastErrorAt.After(*st.LastOKAt)):
		c.Result, c.Detail = "failed", "Its last connection to the app failed: "+st.LastError
	case st.LastOKAt == nil:
		c.Result, c.Detail = "skipped", "Nobody has connected through it yet, so it has not tried."
	}
	return c
}

// nameStep is the step of a connection test about the name people connect by. ip is where it should lead, in words.
func nameStep(host, ip string, proxied bool, err error) PortCheck {
	c := PortCheck{Name: host + " leads past Cloudflare's proxy", Result: "ok"}
	switch {
	case errors.Is(err, deploy.ErrNoRecord):
		c = PortCheck{Name: host + " has a DNS record", Result: "failed", Detail: "It has none, so nobody can connect by this name. Add an A record for it with " + ip + " (at Cloudflare: DNS only, the grey cloud)."}
	case err != nil:
		c.Result, c.Detail = "skipped", fmt.Sprintf("The name could not be looked up (%v). Check this server's DNS, then test again.", err)
	case proxied:
		c.Result, c.Detail = "failed", "It leads to Cloudflare's proxy (the orange cloud) or a tunnel, which carry websites only."
	}
	return c
}

func (s *Server) registerPorts() {
	s.registerPortServers()
	s.registerPortSwitch()
	tags := []string{"Networking"}
	type portsOut struct {
		Body struct {
			Synced bool               `json:"synced" doc:"A route sync has run since the server started; false: states are not known yet."`
			Items  []deploy.RoutePort `json:"items" doc:"The service's public TCP/UDP ports a running deployment serves. A port of its settings that is missing is not deployed or not running."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-resource-ports", Method: http.MethodGet, Path: "/v1/resources/{id}/ports", Tags: tags,
		Summary:     "States of a service's public TCP and UDP ports",
		Description: "Listening, no running replica, asleep (nothing wakes it by this port, as with UDP), starting (the app does not listen yet), the app not answering, its name behind Cloudflare's proxy, closed on purpose, or an error, with what the router saw. Live: routes.status events on the environment's topic."},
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
			"With a second server, that one tries the port from outside; to people who may only look, the test says what the last such check found. A port that another server carries is tried there, from outside, and the server says whether it gets to the app. " +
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
			if _, _, err := s.Authz.Env(ctx, p, authz.Stage, e.ID); err != nil {
				return &struct{ Body PortTest }{s.testPort(ctx, e, head, in.ID, in.Kind, in.Port, false)}, nil
			}
			out, err := inTurn(ctx, s.probes, p.UserID()+" tests", func() PortTest {
				return s.testPort(context.WithoutCancel(ctx), e, head, in.ID, in.Kind, in.Port, true)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body PortTest }{out}, nil
		})
}
