package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/dns"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac"
	"github.com/lu2000luk/kild/core/mesh"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
)

// Public ports through another server (D436): `via` at a TCP or UDP port says
// which server it opens on. Here: what people see of that server, which others
// a port could open on, and that `via` names one there is when somebody sets it.
// core/deploy/via.go sends the ports there, port_probes.go finds out who is
// reached from outside.
//
// `via` is checked where it is set and not where it is applied, as a pinned
// placement is: a server may be gone by then, or in an older state that comes
// back, and the port says so and how to fix it.

var setVia = config.NewBool("net.ports.via.enabled", true, config.GroupOf("Networking"),
	config.Desc("Ports through another server", "A public TCP or UDP port may open on another server of this Kild, which sends the traffic on to where the service runs: for a service on a machine that nobody outside can reach. Off: ports that are open on another server carry nothing until this is on again."))

// Carrier is what people see of a server that ports go through. They may see one of the
// services, so nothing here is about another one; the server's page says the rest to admins.
func (r *nodeRouters) Carrier(id string) deploy.Carrier {
	list, known := r.s.nodes.Places()
	i := slices.IndexFunc(list, func(p nodes.Place) bool { return p.ID == id })
	switch {
	case i < 0 && !known:
		return deploy.Carrier{Name: "Its server"}
	case i < 0:
		return deploy.Carrier{Name: "a server that was removed", Why: "The server this port was open on is not part of this Kild any more, so nobody can connect."}
	}
	p := list[i]
	c := deploy.Carrier{Name: p.Name, Address: r.portAddress(p)}
	r.mu.Lock()
	switch st := r.state[id]; {
	case st == nil:
	case st.fail != "" && !st.has:
		c.Trouble = "Its router did not start"
	case st.err != "" && !st.up:
		c.Trouble = "Its router does not have the newest routes"
	}
	r.mu.Unlock()
	switch {
	case !setVia.Get(r.s.cfg, config.Instance):
		c.Why = "Ports through other servers are turned off in this Kild, so nobody can connect. An admin can turn them on: kild config set net.ports.via.enabled true."
	case !p.Carries:
		c.Why = p.Name + " carries no ports of services, so nobody can connect. An admin can let it: kild nodes set " + p.Name + " --carries-ports on."
	case p.Away:
		c.Why = fmt.Sprintf("%s, which this port is open on, has not answered since %s, so most likely nobody can connect. The port works again by itself when the server is back.", p.Name, p.Since.UTC().Format("2006-01-02 15:04 UTC"))
	}
	return c
}

// portAddress is where people connect to the ports a server carries: the name an
// admin gave it, else the one Kild keeps in DNS, else its public address, first
// one that a check reached. "" while nobody knows any.
func (r *nodeRouters) portAddress(p nodes.Place) string {
	if p.PortName != "" {
		return p.PortName
	}
	if r.s.dns != nil {
		if h := r.s.dns.CarrierHost(p.Name); h != "" && r.s.dns.Created(context.Background(), h) {
			return h
		}
	}
	return r.s.probes.address(p.ID, p.Addresses)
}

// Carriers are the servers that ports can go through, for a name of their own in DNS (core/dns).
// One that an admin gave another name gets none, and keeps what people know already. false until
// a route sync said which have ports now.
func (r *nodeRouters) Carriers() ([]dns.Carrier, bool) {
	list, known := r.s.nodes.Places()
	if len(list) == 0 {
		return nil, known
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !known || !r.listed {
		return nil, false
	}
	var out []dns.Carrier
	for _, p := range list {
		st, named := r.state[p.ID], p.PortName != "" && (r.s.dns == nil || p.PortName != r.s.dns.CarrierHost(p.Name))
		out = append(out, dns.Carrier{ID: p.ID, Label: p.Name, Addresses: p.Addresses, Now: !named && st != nil && st.lately})
	}
	return out, true
}

// names are the hosts by which people reach the ports of other servers, each with
// its server: what an admin set, and those Kild keeps in DNS while a port's settings
// name the server. No service gets one of them.
func (r *nodeRouters) names(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	if r.s.dns != nil {
		own, err := r.s.dns.OwnNames(ctx) // also just after a start, when nobody knows yet what the servers carry
		if err != nil {
			return nil, err
		}
		for _, h := range own {
			out[h], _, _ = strings.Cut(h, ".")
		}
	}
	list, _ := r.s.nodes.Places()
	for _, p := range list {
		if p.PortName != "" {
			out[hostKey(p.PortName)] = p.Name
		}
	}
	return out, nil
}

func (r *nodeRouters) Unreached(p deploy.RoutePort) (why string, everywhere bool) {
	return r.s.probes.unreached(p)
}

// ---- setting it ----

// portServer is the id of the server that a port's via names by its name or id, "" for this one.
func (s *Server) portServer(ref string) (string, error) {
	if ref = strings.TrimSpace(ref); ref == "" || strings.EqualFold(ref, placement.Server) {
		return "", nil
	}
	if !setVia.Get(s.cfg, config.Instance) {
		return "", problem(http.StatusConflict, "ports_via_off", "Ports through other servers are turned off",
			"An admin turned them off, so public ports open on this server only. Turn them on: kild config set net.ports.via.enabled true. Or leave the server out (via).")
	}
	list, _ := s.nodes.Places()
	have := []string{placement.Server}
	for _, p := range list {
		switch {
		case p.ID != ref && !strings.EqualFold(p.Name, ref):
			have = append(have, p.Name)
		case !p.Carries:
			return "", problem(http.StatusConflict, "server_carries_no_ports", p.Name+" carries no ports",
				p.Name+" carries no ports of services: it only builds images, or an admin turned that off. Pick another server, or let it: kild nodes set "+p.Name+" --carries-ports on")
		default:
			return p.ID, nil
		}
	}
	return "", problem(http.StatusUnprocessableEntity, "unknown_server", "No such server", fmt.Sprintf("There is no server %q for the port to open on. There are: %s", ref, strings.Join(have, ", ")))
}

func isPort(m map[string]any) bool { return m["kind"] == "tcp" || m["kind"] == "udp" }

// viasOf are the servers a resource's public ports open on, "" for this one.
func viasOf(r *domain.Resource) map[portKey]string {
	out := map[portKey]string{}
	if r == nil {
		return out
	}
	list, _ := specOf(r).Config["domains"].([]any)
	for _, raw := range list {
		if m, _ := raw.(map[string]any); isPort(m) {
			kind, _ := m["kind"].(string)
			out[portKey{kind, int(cfgNum(m, "publicPort"))}], _ = m["via"].(string)
		}
	}
	return out
}

// setVias turns the servers named in ports into their ids. One that a port has
// already stays as it is, even when it is gone: the rest of the list can still be edited.
func (s *Server) setVias(ports []map[string]any, had map[portKey]string) error {
	for _, m := range ports {
		kind, _ := m["kind"].(string)
		ref, _ := m["via"].(string)
		if ref != "" && ref == had[portKey{kind, int(cfgNum(m, "publicPort"))}] {
			continue
		}
		id, err := s.portServer(ref)
		if err != nil {
			return err
		}
		if m["via"] = id; id == "" {
			delete(m, "via")
		}
	}
	return nil
}

// openHere are a service's public ports that this server listens on now.
func (s *Server) openHere(id string) map[portKey]bool {
	out := map[portKey]bool{}
	for _, p := range s.deploy.RoutePorts(id) {
		if p.Via == "" {
			out[portKey{p.Kind, p.Port}] = true
		}
	}
	return out
}

// filePorts goes through the public ports of a project file that name a server.
func filePorts(b *iac.Body, each func(path string, m map[string]any)) {
	for key, r := range b.Resources {
		if r == nil {
			continue
		}
		cfg, _ := r.Spec["config"].(map[string]any)
		list, _ := cfg["domains"].([]any)
		for i, raw := range list {
			if m, _ := raw.(map[string]any); isPort(m) && m["via"] != nil {
				each(fmt.Sprintf("/resources/%s/spec/config/domains/%d/via", strings.NewReplacer("~", "~0", "/", "~1").Replace(key), i), m)
			}
		}
	}
}

// viaProblems turns the servers' names in a project file into their ids, as the
// document has them, and says which there are none of. live has what is set already.
func (s *Server) viaProblems(b *iac.Body, live *domain.Document) (out []iac.Problem) {
	had := map[string]bool{}
	if live != nil {
		for _, r := range live.Resources {
			for _, via := range viasOf(r) {
				had[via] = true
			}
		}
	}
	filePorts(b, func(path string, m map[string]any) {
		ref, ok := m["via"].(string)
		if ok && ref != "" && had[ref] {
			return
		}
		id, err := s.portServer(ref)
		if !ok {
			err = errors.New("Give a server's name, as kild nodes list has it") //nolint:staticcheck,revive // a sentence people read
		}
		if err != nil {
			var pb *Problem
			msg := err.Error()
			if errors.As(err, &pb) {
				msg = pb.Detail
			}
			out = append(out, iac.Problem{Path: path, Message: msg})
			return
		}
		if m["via"] = id; id == "" {
			delete(m, "via")
		}
	})
	slices.SortFunc(out, func(a, b iac.Problem) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// exportFile is a document as a project file, with the names of the servers its ports open on.
func (s *Server) exportFile(doc *domain.Document) *iac.Body {
	b := iac.Export(doc)
	filePorts(b, func(_ string, m map[string]any) {
		if id, _ := m["via"].(string); s.nodes.Has(id) {
			m["via"] = s.nodes.Name(id)
		}
	})
	return b
}

// portNames are the public ports a server carries, for a sentence.
func portNames(ports []nodes.CarriedPort) string {
	const most = 10
	var out []string
	for i, p := range ports {
		if i == most {
			out = append(out, fmt.Sprintf("and %d more", len(ports)-most))
			break
		}
		out = append(out, fmt.Sprintf("%s %d of %s", strings.ToUpper(p.Kind), p.Port, p.Name))
	}
	return strings.Join(out, ", ")
}

// confirmPorts asks before a change to a server takes ports from the people who use them, or
// the name they come back to: that is the server's also while nothing runs behind its ports.
func (s *Server) confirmPorts(ctx context.Context, n *nodes.Node, name string, carries *bool, portName *string) error {
	ports := s.deploy.CarriedPorts()[n.ID]
	var ends []string
	if name != "" && name != n.Name && s.dns != nil {
		own, err := s.dns.OwnNames(ctx)
		if err != nil {
			return err
		}
		if h := s.dns.CarrierHost(n.Name); slices.Contains(own, h) {
			ends = append(ends, "Kild's DNS record follows the server's name, so people can no longer connect to ports on "+n.Name+" by "+h+", and somebody else can take that name. To keep an address, give it one of its own first: kild nodes set "+n.Name+" --port-name <name>.")
		}
	}
	at := s.routers.Carrier(n.ID).Address
	switch {
	case len(ports) == 0:
	case carries != nil && !*carries && n.CarriesPorts:
		ends = append(ends, "Nobody can connect to the public ports that open on "+n.Name+" any more, until they open on another server.")
	case len(ends) == 0 && portName != nil && *portName != n.PortName && at != "" && at != *portName:
		ends = append(ends, "People who connect to ports on "+n.Name+" by "+at+" keep doing so only while that still leads there. Services get the new address with their next deployment.")
	}
	if len(ends) == 0 {
		return nil
	}
	if len(ports) > 0 {
		ends = append(ends, "Ports: "+portNames(ports)+".")
	}
	return problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required", strings.Join(ends, " ")+" Repeat the request with \"confirm\": true.")
}

// recordVias writes to the audit log which public ports begin, end or change to
// open on another server with a revision.
func (s *Server) recordVias(ctx context.Context, tx store.Tx, e *domain.Environment, before, after *domain.Document) error {
	name := func(via string) string {
		switch {
		case via == "":
			return placement.Server
		case !s.nodes.Has(via):
			return via
		}
		return s.nodes.Name(via)
	}
	for _, id := range sortedKeys(mergeKeys(before.Resources, after.Resources)) {
		was, now := viasOf(before.Resources[id]), viasOf(after.Resources[id])
		var changed []map[string]any
		for k := range mergeKeys(was, now) {
			if was[k] == now[k] {
				continue
			}
			m := map[string]any{"kind": k.proto, "port": k.port}
			if via, ok := was[k]; ok {
				m["from"] = name(via)
			}
			if via, ok := now[k]; ok { // without it the port is closed
				m["to"] = name(via)
			}
			changed = append(changed, m)
		}
		if len(changed) == 0 {
			continue
		}
		slices.SortFunc(changed, func(a, b map[string]any) int {
			return strings.Compare(fmt.Sprint(a["kind"], a["port"]), fmt.Sprint(b["kind"], b["port"]))
		})
		r := cmp.Or(after.Resources[id], before.Resources[id])
		if err := audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "port.server", TargetKind: "service", TargetID: id, TargetName: r.Name, ProjectID: e.ProjectID,
			Meta: map[string]any{"environment": e.Name, "ports": changed}}); err != nil {
			return err
		}
	}
	return nil
}

func mergeKeys[K comparable, V any](a, b map[K]V) map[K]bool {
	out := make(map[K]bool, len(a)+len(b))
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// ---- choosing one ----

// PortServer is a server that a public port of a service could open on.
type PortServer struct {
	ID        string     `json:"id" doc:"For via. server: the one Kild itself runs on, where a port opens without via."`
	Name      string     `json:"name"`
	Region    string     `json:"region,omitempty"`
	State     string     `json:"state" enum:"reached,not_reached,not_checked,taken,not_allowed,offline" doc:"reached: another server of this Kild got to it from outside; not_reached: it tried and did not; not_checked: nobody could try, reason says why; taken: another program there has the port; not_allowed: an admin turned it off for this server or for all; offline: it is not connected, or cannot send anything to where the service runs."`
	Usable    bool       `json:"usable" doc:"The port can open there and is not known to be out of reach: reached, or not_checked."`
	Current   bool       `json:"current" doc:"By the newest settings the port is open there now."`
	RunsHere  bool       `json:"runsHere" doc:"The service runs there, so its traffic does not cross the network between the servers."`
	Address   string     `json:"address,omitempty" doc:"Where people would connect: host:port, or only the host while no port is given. Missing while Kild does not know it."`
	CannotRun string     `json:"cannotRun,omitempty" doc:"Why the service itself cannot run there, so switch-port-server is refused. Missing: it can, or nothing of it runs."`
	Reason    string     `json:"reason,omitempty"`
	Fix       string     `json:"fix,omitempty"`
	Command   string     `json:"command,omitempty" doc:"The command that fixes it."`
	On        string     `json:"on,omitempty" doc:"The server to run the command on. Missing: wherever you use the CLI."`
	DelayMs   float64    `json:"delayMs,omitempty" doc:"What the way from there to where the service runs adds to every round trip. Missing: none, or not measured yet."`
	Direct    bool       `json:"direct" doc:"The two servers talk directly. false: through a third one, or over a node's own connection to the server, which is slow for UDP."`
	CheckedAt *time.Time `json:"checkedAt,omitempty" doc:"When it was tried."`
}

// portServers looks which servers a port could open on, best first: those people
// get to, then those in the service's region, then the shortest way to it. One that is being
// emptied comes behind them. port 0 is one that is not picked yet. homes: where the
// service runs. only: look at this server alone, "" for all. again: earlier answers do not count.
func (s *Server) portServers(ctx context.Context, e *domain.Environment, r *domain.Resource, homes []string, k portKey, only string, again, admin bool) []PortServer {
	age := setViaCheckAge.Get(s.cfg, config.Instance)
	cur, isOpen := viasOf(r)[k]
	at := func(host string) string {
		if host == "" || k.port == 0 {
			return host
		}
		return net.JoinHostPort(host, strconv.Itoa(k.port))
	}
	probe := func(c *PortServer) {
		pk := probeKey{c.ID, k.proto, k.port}
		v, ok := s.probes.known(pk, age)
		if again || !ok {
			v = s.probes.check(pk)
		}
		c.State, c.Reason, c.Fix, c.Command, c.On, c.CheckedAt = v.state, v.why, v.fix, v.command, v.on, &v.at
		if v.state == portTaken {
			c.Reason = fmt.Sprintf("Another program on %s has %s port %d", c.Name, strings.ToUpper(k.proto), k.port)
			if admin && v.owner != "" {
				c.Reason += ": " + v.owner
			}
			c.Fix = "Give the port another number, or stop that program"
		}
	}
	here := PortServer{ID: placement.Server, Name: placement.Server, Region: placement.SetServerRegion.Get(s.cfg, config.Instance), Current: isOpen && cur == "", RunsHere: slices.Contains(homes, placement.Server), Direct: true}
	list, _ := s.nodes.Places()
	out := make([]PortServer, len(list)+1)
	leaving := map[string]bool{}
	for _, p := range list {
		leaving[p.ID] = p.Draining
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		if only != "" && only != placement.Server {
			return
		}
		host := s.hostHere(e, r, k)
		here.Address = at(host)
		if s.away(&here, homes); here.State == "" {
			lctx, cancel := context.WithTimeout(ctx, setPortTestTimeout.Get(s.cfg, config.Instance))
			proxied, _, _ := s.deploy.CheckPortName(lctx, host)
			cancel()
			if probe(&here); proxied && here.State != portTaken {
				here.State, here.Command, here.On = portNotReached, "", ""
				here.Reason = "The name " + host + " leads to Cloudflare, which carries websites only"
				here.Fix = "Give ports a name of their own that leads straight here: a DNS record that is \"DNS only\" (grey cloud) with this server's IP address, then kild config set ui.forms.domains.tcp_host <name>"
			}
		}
		out[0] = here
	})
	for i, p := range list {
		if only != "" && only != p.ID {
			continue
		}
		wg.Go(func() {
			c := PortServer{ID: p.ID, Name: p.Name, Region: p.Region, Current: isOpen && cur == p.ID, RunsHere: slices.Contains(homes, p.ID), Direct: true}
			switch {
			case !setVia.Get(s.cfg, config.Instance):
				c.State, c.Reason, c.Fix, c.Command = "not_allowed", "Ports through other servers are turned off in this Kild", "An admin can turn them on", "kild config set net.ports.via.enabled true"
			case !p.Carries:
				c.State, c.Reason, c.Fix, c.Command = "not_allowed", p.Name+" carries no ports of services", "An admin can let it", "kild nodes set "+p.Name+" --carries-ports on"
				if p.OnlyBuilds {
					c.Reason = p.Name + " only builds images"
				}
			case !p.Connected:
				c.State, c.Reason, c.Fix, c.Command = portOffline, p.Name+" is not connected to Kild now", "Look at what it says", "kild nodes show "+p.Name
			default:
				if s.away(&c, homes); c.State == "" {
					probe(&c)
				}
				if p.Draining && c.State == portReached {
					c.Reason, c.Fix, c.Command = p.Name+" is being emptied, and once it is off nobody gets to its ports", "Take it only if it stays on", "kild nodes uncordon "+p.Name
				}
			}
			c.Address = at(s.routers.portAddress(p)) // after the check: of several addresses, the one it got to
			out[i+1] = c
		})
	}
	wg.Wait()
	out = slices.DeleteFunc(out, func(c PortServer) bool { return c.ID == "" }) // not looked at
	near := map[string]bool{}
	for i := range out {
		c := &out[i]
		c.Usable = c.State == portReached || c.State == portNotChecked
		if c.RunsHere && c.Region != "" {
			near[c.Region] = true
		}
	}
	rank := func(c PortServer) int {
		switch {
		case !c.Usable:
			return 3
		case leaving[c.ID]: // somebody is about to switch it off
			return 2
		case c.State == portReached:
			return 0
		}
		return 1
	}
	far := func(c PortServer) int { // a way nobody measured is no short one
		switch {
		case c.RunsHere:
			return 0
		case c.Direct && c.DelayMs > 0:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(out, func(a, b PortServer) int {
		return cmp.Or(rank(a)-rank(b), btoi(!near[a.Region])-btoi(!near[b.Region]), far(a)-far(b), cmp.Compare(a.DelayMs, b.DelayMs), strings.Compare(a.Name, b.Name))
	})
	return out
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// away fills in the way from a server to where the service runs, and says so when there is none.
func (s *Server) away(c *PortServer, homes []string) {
	if c.RunsHere {
		return
	}
	var best mesh.Path
	for _, h := range homes {
		p := s.mesh.Way(c.ID, h)
		if best.State == "" || p.State != mesh.Down && (best.State == mesh.Down || p.LatencyMs < best.LatencyMs) {
			best = p
		}
	}
	c.DelayMs, c.Direct = best.LatencyMs, best.State == mesh.Direct
	switch best.State {
	case mesh.Down:
		c.State, c.Reason, c.Fix, c.Command, c.On = portOffline, c.Name+" cannot send anything to the server the service runs on. "+best.Reason, best.Fix, best.Command, best.On
	case mesh.Unknown: // the network between the servers is off, or one of the two is away
		node := c.ID
		if node == placement.Server && len(homes) > 0 {
			node = homes[0]
		}
		var pb *nodes.Problem
		if errors.As(s.mesh.Reaches(node), &pb) {
			c.State, c.Reason = portOffline, pb.Detail
		}
	}
}

// hostHere is the name people connect to a port of this server by: the port's own, or the one a new port gets.
func (s *Server) hostHere(e *domain.Environment, r *domain.Resource, k portKey) string {
	chain := envChain(e)
	host := k.proto + "." + strings.Trim(strings.TrimSpace(config.UIDomainsBase.Get(s.cfg, chain)), ".")
	list, _ := specOf(r).Config["domains"].([]any)
	for _, raw := range list {
		if m, _ := raw.(map[string]any); isPort(m) && k.port > 0 && m["kind"] == k.proto && int(cfgNum(m, "publicPort")) == k.port {
			host, _ = m["host"].(string)
		}
	}
	return vars.TCPHost(host, config.UIDomainsTCPHost.Get(s.cfg, chain), config.PublicHost(s.cfg))
}

func (s *Server) registerPortServers() {
	s.cfg.OnChange(func(_ config.Ref, key string) { // turned on or off, however that was done: the ports follow at once
		if key == setVia.Key {
			s.deploy.ResyncRoutes()
		}
	})
	type portServersIn struct {
		ID    string `path:"id" doc:"Resource id. One that is only staged works too."`
		Kind  string `query:"kind" enum:"tcp,udp" default:"tcp"`
		Port  int    `query:"port" minimum:"0" maximum:"65535" doc:"The public port. 0 or missing: one that is not picked yet, so any free one is tried."`
		Check bool   `query:"check" doc:"Try every server again. Else answers younger than net.ports.via.check_age are used."`
	}
	type portServersOut struct {
		Body struct {
			Items   []PortServer `json:"items" nullable:"false" doc:"Best first. The first one that is usable is the one to offer."`
			Running bool         `json:"running" doc:"The service runs, so it can also go to the server (switch-port-server). false: set where it runs (config.placement) in its settings instead."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-port-servers", Method: http.MethodGet, Path: "/v1/resources/{id}/ports/servers", Tags: []string{"Networking"},
		Summary: "Servers a public port could open on",
		Description: "Every server of this Kild, with whether people outside get to it: it opens the port for a moment, and another server with another public address tries to reach it there. " +
			"Waits for the tries, up to net.ports.via.probe_open. Needs the right to change the service. To open a port there, set via at the port in the service's domains to the server's id."},
		func(ctx context.Context, in *portServersIn) (*portServersOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, r, err := s.resourceOrStaged(ctx, p, in.ID)
			if err == nil {
				_, _, err = s.Authz.Env(ctx, p, authz.Stage, e.ID)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			where, running, err := s.deploy.Elsewhere(ctx, e.ID, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out, admin := &portServersOut{}, s.isAdmin(ctx, p)
			out.Body.Items, err = inTurn(ctx, s.probes, p.UserID(), func() []PortServer {
				return s.portServers(context.WithoutCancel(ctx), e, r, where.On, portKey{in.Kind, in.Port}, "", in.Check, admin)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			for i := range out.Body.Items {
				if c := &out.Body.Items[i]; running && !c.RunsHere {
					c.CannotRun = cmp.Or(where.No, where.Why[c.ID])
				}
			}
			out.Body.Running = running
			return out, nil
		})
}
