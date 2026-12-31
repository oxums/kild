package sandbox

// Exposed ports (D119): a sandbox port on a public host in real time, as
// E2B's getHost(port) gives https://<port>-<sandbox>.<domain>. Exposing one
// stores it on the sandbox record and syncs the routers at once (no deploy,
// no changeset): the routers' tables are level-triggered from the database
// (core/deploy routes.go), and SandboxRoutes adds every running sandbox's
// exposed ports to them, so a restart, a pause (the route shows the Offline page, D126), a resume
// (it comes back) or a delete (gone with the record) converges by itself.
//
// Private ports (the default, sandbox.ports.visibility) answer 401 unless
// the request carries the sandbox's access token: the X-Kild-Access-Token
// header (API clients, like Daytona's x-daytona-preview-token and E2B's
// e2b-traffic-access-token), or the kild_sandbox cookie that opening the
// URL once with ?kild_token=<token> sets (browsers, like CodeSandbox's
// preview tokens and Vercel's protection bypass). The check is router rules
// (core/router), so every router runs it.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

const (
	PortProvisioning = "provisioning"
	PortReady        = "ready"
	PortPaused       = "paused"
	PortError        = "error"

	// How a private port's caller shows the sandbox's access token.
	TokenHeader = "X-Kild-Access-Token"
	TokenCookie = "kild_sandbox"
	TokenQuery  = "kild_token"
)

var (
	setPortsMax = config.NewInt("sandbox.ports.max_per_sandbox", 10,
		config.Desc("Exposed ports per sandbox", "How many ports of one sandbox may be on a public host at once."), config.Range(0, 1000), scopes)
	setPortsVisibility = config.NewEnum("sandbox.ports.visibility", "private", []string{"private", "public"},
		config.Desc("Exposed port access", "private: a request needs the sandbox's access token (the X-Kild-Access-Token header, or the cookie its Open link sets). "+
			"public: anyone with the URL reaches it. A request can choose either."), scopes)
	setPortsPattern = config.NewString("sandbox.ports.host_pattern", "{port}-{sandbox}",
		config.Desc("Exposed port host", "The host of an exposed port, before .<ui.forms.domains.base>. {port} is the port, {sandbox} the sandbox id as a hostname (sandbox-01j…). "+
			"Keep it one label so the base's wildcard DNS record and certificate cover it."), scopes, config.IsAdvanced())
	setPortsCookieAge = config.NewDuration("sandbox.ports.cookie_max_age", 24*time.Hour,
		config.Desc("Access cookie lifetime", "How long a browser that opened a private port's link stays let in."), config.UnitOf("ms"), config.Range(60_000, 365*24*3_600_000), scopes)
	setPortsDetectTimeout = config.NewDuration("sandbox.ports.detect_timeout", 5*time.Second,
		config.Desc("Listening port check timeout", "How long reading a sandbox's listening ports (/proc/net/tcp) may take."), config.UnitOf("ms"), config.Range(500, 60_000), scopes, config.IsAdvanced())
)

// SandboxPort is one exposed port.
type SandboxPort struct {
	Port      int       `json:"port"`
	Host      string    `json:"host" doc:"Its generated host: sandbox.ports.host_pattern under the base of the publisher it was made for (via)."`
	Via       string    `json:"via,omitempty" doc:"The publisher its host was made for (D126): router, or an n/cf or n/ts instance id. Empty: router (made before D126)."`
	URL       string    `json:"url" doc:"https://<host>."`
	Domain    string    `json:"domain,omitempty" doc:"A custom domain that serves it too. It needs a CNAME record to host; the router gets its certificate as for a service's custom domain."`
	Public    bool      `json:"public" doc:"false: requests need the sandbox's access token."`
	State     string    `json:"state" enum:"provisioning,ready,paused,error" doc:"ready: the router serves it. paused: the sandbox is paused and the URL shows an Offline page. provisioning: it opens once the sandbox runs."`
	Message   string    `json:"message,omitempty" doc:"What is wrong and how to fix it, or what it waits for."`
	Error     string    `json:"error,omitempty" doc:"What the router reported when it was last provisioned."`
	Router    string    `json:"router" doc:"The router (ingress instance) that serves it."`
	CreatedBy string    `json:"createdBy,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// PortExpose exposes a port (again: it replaces that port's domain and access).
type PortExpose struct {
	Port   int    `json:"port" minimum:"1" maximum:"65535" doc:"The port the app listens on inside the sandbox (on 0.0.0.0 or ::, not 127.0.0.1)."`
	Domain string `json:"domain,omitempty" maxLength:"253" doc:"Also serve it on this custom domain (CNAME it to the generated host)."`
	Public *bool  `json:"public,omitempty" doc:"Default: sandbox.ports.visibility (private)."`
	Via    string `json:"via,omitempty" maxLength:"128" doc:"Publish it through router, an n/cf instance (a name under its wildcard, through Cloudflare Tunnel) or an n/ts instance (a Tailscale Service on your tailnet). Default: net.publish.sandbox_ports, else net.publish.via. Exposing an exposed port again with another via moves it."`
}

// SandboxPortList is a sandbox's exposed ports and how to reach the private ones.
type SandboxPortList struct {
	Items         []SandboxPort `json:"items"`
	AccessToken   string        `json:"accessToken,omitempty" doc:"Private ports let in requests with this in the X-Kild-Access-Token header, or browsers that opened <url>?kild_token=<this> once (it sets a cookie)."`
	Max           int           `json:"max" doc:"sandbox.ports.max_per_sandbox."`
	DefaultPublic bool          `json:"defaultPublic" doc:"sandbox.ports.visibility is public: a port exposed without public is public."`
}

// ListeningPort is a TCP port something listens on inside the sandbox.
type ListeningPort struct {
	Port     int  `json:"port"`
	Loopback bool `json:"loopback" doc:"Only on 127.0.0.1 or ::1: the router cannot reach it. Make the app listen on 0.0.0.0 (e.g. --host 0.0.0.0)."`
	Exposed  bool `json:"exposed"`
}

// Routing is how sandboxes reach the routers (the deploy engine, wired by the API).
type Routing struct {
	// Router is the ingress instance an environment's routes go to ("" when none).
	Router func(ctx context.Context, env Env) (string, error)
	// Sync applies every router's table now and answers the router's error per HTTP port of the sandbox.
	Sync func(ctx context.Context, sandboxID string) (map[int]string, error)
	// Resync asks for a sync soon (a sandbox with ports paused, resumed or went).
	Resync func()
	// Taken reports whether host already leads to something.
	Taken func(ctx context.Context, host string) (bool, error)
	// Own reports whether host is the dashboard's: what answers there is sent the
	// session cookie of everybody who signs in.
	Own func(host string) bool
	// Publish resolves a port's via ("": the setting) to the publisher's id
	// and the base its names go under, or a *Problem saying why it can't
	// make names (D126). nil: the router, under ui.forms.domains.base.
	Publish func(ctx context.Context, env Env, via string) (string, string, error)
	// Offline is the pages a paused sandbox's port shows (D126), or with cut one
	// that runs on a machine the router cannot reach (D371); nil: none.
	Offline func(ctx context.Context, env Env, name string, cut bool) *ingressv1.RoutePages
}

// UseRouting wires the routers in (before Start).
func (m *Manager) UseRouting(r Routing) { m.o.Routing = r }

// refreshPorts sets each port's state from the sandbox's.
func (r *record) refreshPorts() {
	for i := range r.Ports {
		p := &r.Ports[i]
		switch r.State {
		case StateRunning:
			p.State, p.Message = PortReady, ""
			if p.Error != "" {
				p.State, p.Message = PortError, p.Error
			}
		case StateCreating, StateResuming:
			p.State, p.Message = PortProvisioning, "It opens as soon as the sandbox runs."
		case StatePaused, StatePausing:
			p.State, p.Message = PortPaused, "The sandbox is paused: the URL shows an Offline page and answers again once you resume it."
		default:
			p.State, p.Message = PortError, "The sandbox is "+r.State+", so nothing answers here. Delete it, create another and expose the port again."
		}
	}
}

// refreshPorts sets each port's state from the sandbox's, and from whether the router can get to its machine.
func (m *Manager) refreshPorts(rec *record) {
	rec.refreshPorts()
	if len(rec.Ports) == 0 {
		return
	}
	if err := m.cut(rec); err != nil {
		for i := range rec.Ports {
			rec.Ports[i].State, rec.Ports[i].Message = PortError, err.Error()
		}
	}
}

// cut is why the router cannot reach a running sandbox on a node, nil when it can or nobody can tell.
func (m *Manager) cut(rec *record) error {
	node := nodeOf(rec.Backend)
	if node == "" || rec.State != StateRunning || rec.Network == NetNone {
		return nil
	}
	if m.o.Dead != nil {
		if err := m.o.Dead(node); err != nil {
			return err
		}
	}
	if m.o.Where != nil && m.o.Where(node, rec.ID) != "" {
		return nil
	}
	if err := m.path(node); err != nil {
		return err
	}
	return problem(409, "no_path", "The router cannot reach this sandbox",
		"It started before its machine and the server shared a network, so it has an address only that machine knows. It keeps that address when it is paused and resumed. Rebuild it when it is a dev box (kild devbox <name> rebuild), or create a new sandbox.")
}

// Ports lists a sandbox's exposed ports with its access token.
func (m *Manager) Ports(ctx context.Context, id string) (*SandboxPortList, error) {
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return nil, err
	}
	m.refreshPorts(rec)
	return m.portList(rec), nil
}

func (m *Manager) portList(rec *record) *SandboxPortList {
	items := rec.Ports
	if items == nil {
		items = []SandboxPort{}
	}
	c := rec.env().chain()
	return &SandboxPortList{Items: items, AccessToken: rec.AccessToken, Max: setPortsMax.Get(m.cfg, c), DefaultPublic: setPortsVisibility.Get(m.cfg, c) == "public"}
}

// Expose puts a port on its public host now (or changes an exposed one) and answers once the routers serve it.
func (m *Manager) Expose(ctx context.Context, id, actor string, req PortExpose) (*SandboxPort, *SandboxPortList, error) {
	unlock := m.lock(id)
	defer unlock()
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return nil, nil, err
	}
	chain := rec.env().chain()
	if req.Port < 1 || req.Port > 65535 {
		return nil, nil, problem(422, "invalid", "Port not valid", "A port is 1-65535: the one the app listens on inside the sandbox.")
	}
	i := slices.IndexFunc(rec.Ports, func(p SandboxPort) bool { return p.Port == req.Port })
	if mx := setPortsMax.Get(m.cfg, chain); i < 0 && len(rec.Ports) >= mx {
		return nil, nil, problem(409, "limit", "Too many exposed ports", fmt.Sprintf("This sandbox exposes %d ports, the most sandbox.ports.max_per_sandbox allows. Remove one, or raise the setting.", len(rec.Ports)))
	}
	if node := nodeOf(rec.Backend); node != "" {
		if err := cmp.Or(m.path(node), m.cut(rec)); err != nil {
			return nil, nil, err
		}
	}
	switch {
	case rec.Network == NetNone:
		return nil, nil, problem(409, "no_network", "This sandbox has no network",
			"It was created with network none (loopback only), so nothing outside can reach its ports. Create a sandbox with network isolated or private.")
	case rec.Attachment == "" && rec.State != StateCreating:
		return nil, nil, problem(409, "no_network", "This sandbox has no network",
			"No network component was set up when it started, so the router cannot reach it. Add a net instance in Settings → Components, then create a new sandbox.")
	case m.o.Routing.Router == nil || m.o.Routing.Sync == nil:
		return nil, nil, problem(409, "no_router", "No router", "Exposed ports need the deploy engine's routers; this server runs without them.")
	}
	rt, err := m.o.Routing.Router(ctx, rec.env())
	if err != nil {
		return nil, nil, err
	}
	if rt == "" {
		return nil, nil, problem(409, "no_router", "No router is set up",
			"Exposed ports are served by a router. Add one in Settings → Components (kind n, e.g. n/caddy) and mark it default, or set deploy.instance.ingress.")
	}
	via, base := "router", strings.Trim(strings.ToLower(config.UIDomainsBase.Get(m.cfg, chain)), ".")
	if m.o.Routing.Publish != nil {
		if via, base, err = m.o.Routing.Publish(ctx, rec.env(), req.Via); err != nil {
			return nil, nil, err
		}
	}
	if base == "" {
		return nil, nil, problem(409, "no_domain_base", "No generated-domain base",
			"Exposed ports get <port>-<sandbox>.<base>. Set ui.forms.domains.base (Settings › Networking, or kild config set ui.forms.domains.base apps.example.com) to a domain whose wildcard DNS record points here.")
	}
	head := strings.ToLower(strings.NewReplacer("{port}", strconv.Itoa(req.Port), "{sandbox}", hostname(rec.ID)).Replace(setPortsPattern.Get(m.cfg, chain)))
	host := head + "." + base
	if !validHost(host) {
		return nil, nil, problem(409, "invalid_pattern", "The exposed port host is not valid",
			fmt.Sprintf("sandbox.ports.host_pattern gives %q: use letters, digits and dashes with {port} and {sandbox}, each label at most 63 characters.", host))
	}
	own := func(h, had string) bool { return m.o.Routing.Own != nil && h != had && m.o.Routing.Own(h) }
	var had SandboxPort
	if i >= 0 {
		had = rec.Ports[i]
	}
	if own(host, had.Host) {
		return nil, nil, problem(409, "invalid_pattern", "That name is Kild's own",
			fmt.Sprintf("sandbox.ports.host_pattern gives %s, the address of Kild's dashboard (server.public_url): a sandbox there would be sent people's sign-ins. Put {port} and {sandbox} in the pattern (kild config set sandbox.ports.host_pattern \"{port}-{sandbox}\").", host))
	}
	dom := strings.Trim(strings.ToLower(strings.TrimSpace(req.Domain)), ".")
	if dom != "" {
		switch {
		case !validHost(dom) || !strings.Contains(dom, "."):
			return nil, nil, problem(422, "invalid", "Domain not valid", fmt.Sprintf("%q is not a domain name: use something like app.example.com (no scheme, path or wildcard).", req.Domain))
		case dom == host:
			dom = ""
		case own(dom, had.Domain):
			return nil, nil, problem(409, "domain_taken", "That name is Kild's own", dom+" is the address of Kild's dashboard (server.public_url): a sandbox there would be sent people's sign-ins. Pick another domain.")
		case m.o.Routing.Taken != nil:
			taken, err := m.o.Routing.Taken(ctx, dom)
			if err != nil {
				return nil, nil, err
			}
			if taken && had.Domain != dom {
				return nil, nil, problem(409, "domain_taken", "That domain is in use", dom+" already leads to a service, another sandbox, a TCP address or one of the servers. Remove it there first, or pick another domain.")
			}
		}
	}
	public := setPortsVisibility.Get(m.cfg, chain) == "public"
	if req.Public != nil {
		public = *req.Public
	}
	if !public && rec.AccessToken == "" {
		rec.AccessToken = router.NewBypassSecret()
	}
	p := SandboxPort{Port: req.Port, Host: host, Via: via, URL: "https://" + host, Domain: dom, Public: public, Router: rt, CreatedBy: actor, CreatedAt: m.o.Now().UTC()}
	if i >= 0 {
		p.CreatedBy, p.CreatedAt = rec.Ports[i].CreatedBy, rec.Ports[i].CreatedAt
		rec.Ports[i] = p
	} else {
		rec.Ports = append(rec.Ports, p)
		slices.SortFunc(rec.Ports, func(a, b SandboxPort) int { return a.Port - b.Port })
	}
	if err := m.save(ctx, rec); err != nil {
		return nil, nil, err
	}
	if rec.State == StateRunning {
		m.provision(ctx, rec)
	}
	out := rec.Ports[slices.IndexFunc(rec.Ports, func(x SandboxPort) bool { return x.Port == req.Port })]
	return &out, m.portList(rec), nil
}

// provision syncs the routers now and records what they report per port.
func (m *Manager) provision(ctx context.Context, rec *record) {
	errs, err := m.o.Routing.Sync(ctx, rec.ID)
	if err != nil { // a failed router elsewhere fails the sync too: the route statuses are what counts here
		m.log.Warn("sandbox: syncing routes for its ports", "sandbox", rec.ID, "err", err)
	}
	changed := false
	for i := range rec.Ports {
		if e := errs[rec.Ports[i].Port]; e != rec.Ports[i].Error {
			rec.Ports[i].Error, changed = e, true
		}
	}
	if changed {
		if err := m.save(context.WithoutCancel(ctx), rec); err != nil {
			m.log.Warn("sandbox: saving its ports", "sandbox", rec.ID, "err", err)
		}
	}
}

// Unexpose takes a port off its public host now.
func (m *Manager) Unexpose(ctx context.Context, id string, port int) (*SandboxPortList, error) {
	unlock := m.lock(id)
	defer unlock()
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(rec.Ports, func(p SandboxPort) bool { return p.Port == port })
	if i < 0 {
		return nil, problem(404, "not_found", "That port is not exposed", fmt.Sprintf("%s exposes no port %d (it may have been removed already).", id, port))
	}
	rec.Ports = slices.Delete(rec.Ports, i, i+1)
	if err := m.save(ctx, rec); err != nil {
		return nil, err
	}
	if m.o.Routing.Sync != nil {
		if _, err := m.o.Routing.Sync(ctx, rec.ID); err != nil {
			m.log.Warn("sandbox: syncing routes after removing a port", "sandbox", rec.ID, "err", err)
		}
	}
	return m.portList(rec), nil
}

// Listening reads the TCP ports something listens on inside a running sandbox (/proc/net/tcp and tcp6).
func (m *Manager) Listening(ctx context.Context, id string) ([]ListeningPort, error) {
	rec, err := m.running(ctx, id)
	if err != nil {
		return nil, err
	}
	res, err := m.Run(ctx, id, SandboxExec{Command: "cat /proc/net/tcp /proc/net/tcp6 2>/dev/null; true", Quiet: true, // looking at a sandbox does not keep it up
		TimeoutMs: int(setPortsDetectTimeout.Get(m.cfg, rec.env().chain()).Milliseconds())})
	if err != nil {
		return nil, err
	}
	out := parseListening(res.Stdout)
	for i := range out {
		out[i].Exposed = slices.ContainsFunc(rec.Ports, func(p SandboxPort) bool { return p.Port == out[i].Port })
	}
	return out, nil
}

// parseListening reads /proc/net/tcp{,6}: rows in state 0A (LISTEN), local
// address as hex ip:port. A port is loopback when every socket on it is.
// shortcut: reads addresses as little-endian (x86, arm64); big-endian hosts would misreport loopback.
func parseListening(s string) []ListeningPort {
	lo := map[int]bool{}
	var ports []int
	for line := range strings.SplitSeq(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[3] != "0A" {
			continue
		}
		addr, ph, ok := strings.Cut(f[1], ":")
		p, err := strconv.ParseUint(ph, 16, 16)
		if !ok || err != nil || p == 0 {
			continue
		}
		l := loopbackHex(strings.ToUpper(addr))
		if prev, seen := lo[int(p)]; seen {
			lo[int(p)] = prev && l
			continue
		}
		lo[int(p)] = l
		ports = append(ports, int(p))
	}
	slices.Sort(ports)
	out := make([]ListeningPort, 0, len(ports))
	for _, p := range ports {
		out = append(out, ListeningPort{Port: p, Loopback: lo[p]})
	}
	return out
}

func loopbackHex(a string) bool {
	switch len(a) {
	case 8: // 127.0.0.0/8: the first byte is last
		return strings.HasSuffix(a, "7F")
	case 32: // ::1, or ::ffff:127.x.y.z
		return a == "00000000000000000000000001000000" || strings.HasPrefix(a, "0000000000000000FFFF0000") && strings.HasSuffix(a, "7F")
	}
	return false
}

func validHost(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for l := range strings.SplitSeq(h, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, c := range l {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// AddRoutes adds every running sandbox's exposed ports to the routers'
// tables (deploy.SandboxRoutes). Hosts a service already routes stay the
// service's. One query, and one ListAttachments per network instance.
// A paused sandbox's ports keep their routes with no endpoints (D126): the
// router answers the Offline page, and Cloudflare and Tailscale keep
// publishing the name, so the URL never stops resolving. So do those of one on
// a node the router has no way to (D371). Hosts under an exposure's base are
// handed to it afterwards (deploy claimRoutes).
func (m *Manager) AddRoutes(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot) {
	recs, err := all[record](ctx, m.st, KindSandbox, nil)
	if err != nil {
		m.log.Warn("sandbox: listing sandboxes for routes", "err", err)
		return
	}
	taken := map[string]bool{}
	for _, t := range tables {
		for _, r := range t.HttpRoutes {
			for _, h := range r.Hosts {
				taken[h] = true
			}
		}
	}
	addrs := map[string]map[string]string{} // network instance → workload id → ipv4
	for _, rec := range recs {
		paused := rec.State == StatePaused || rec.State == StatePausing || rec.State == StateResuming
		if rec.State != StateRunning && !paused || len(rec.Ports) == 0 || rec.NetInstance == "" && !paused {
			continue
		}
		ip, cut := "", false
		if node := nodeOf(rec.NetInstance); node != "" && !paused { // known here, so a node that is away for a moment keeps its routes
			if cut = m.cut(rec) != nil; !cut {
				ip = m.o.Where(node, rec.ID)
			}
		} else if !paused {
			if _, ok := addrs[rec.NetInstance]; !ok {
				addrs[rec.NetInstance] = m.attachments(ctx, rec.NetInstance)
			}
			if ip = addrs[rec.NetInstance][rec.ID]; ip == "" {
				continue
			}
		}
		var pages *ingressv1.RoutePages
		if (paused || cut) && m.o.Routing.Offline != nil {
			name := rec.Name
			if name == "" {
				name = rec.ID
			}
			pages = m.o.Routing.Offline(ctx, rec.env(), name, cut)
		}
		cookieAge := setPortsCookieAge.Get(m.cfg, rec.env().chain())
		for _, p := range rec.Ports {
			t := tables[p.Router]
			if t == nil {
				continue // the router is gone or off
			}
			var hosts []string
			for _, h := range []string{p.Host, p.Domain} {
				if h != "" && !taken[h] {
					hosts = append(hosts, h)
				}
			}
			if len(hosts) == 0 {
				continue
			}
			route := &ingressv1.HttpRoute{Id: rec.ID + ":" + strconv.Itoa(p.Port), Hosts: hosts, ResourceId: rec.ID, Websockets: true, DnsTarget: p.Host, Pages: pages}
			if ip != "" {
				route.Endpoints = []*ingressv1.Endpoint{{Address: net.JoinHostPort(ip, strconv.Itoa(p.Port)), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1, Replica: "0"}}
			}
			if !p.Public {
				route.RulesJson = privateRules(rec.ID, rec.AccessToken, cookieAge)
			}
			t.HttpRoutes = append(t.HttpRoutes, route)
			for _, h := range hosts {
				taken[h] = true // a custom domain two sandboxes claim goes to the first
			}
		}
	}
}

func (m *Manager) attachments(ctx context.Context, netID string) map[string]string {
	out := map[string]string{}
	n, err := m.comps.Network(netID)
	if err != nil {
		return out
	}
	res, err := n.ListAttachments(ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
	if err != nil {
		m.log.Warn("sandbox: listing network attachments for routes", "network", netID, "err", err)
		return out
	}
	for _, a := range res.Msg.Attachments {
		out[a.WorkloadId] = a.Ipv4
	}
	return out
}

// privateRules let in only requests with the access token (header, cookie
// or query); the query also sets the cookie, so a browser opens it once.
func privateRules(id, token string, cookieAge time.Duration) string {
	if token == "" {
		token = router.NewBypassSecret() // never open by accident: nobody holds this one
	}
	cookie := TokenCookie + "=" + token + "; Path=/; Max-Age=" + strconv.Itoa(int(cookieAge/time.Second)) + "; HttpOnly; Secure; SameSite=Lax"
	rs := []router.Rule{
		{ID: "kild-sandbox-cookie", Name: "Private port: remember the access token",
			When: &router.Cond{Field: "query", Key: TokenQuery, Op: "equals", Value: token},
			Then: router.Action{Type: "headers", Headers: []router.HeaderOp{{Where: "response", Op: "add", Name: "Set-Cookie", Value: cookie}}}},
		{ID: "kild-sandbox-private", Name: "Private port: access token required",
			When: &router.Cond{Not: true, Any: []router.Cond{
				{Field: "header", Key: TokenHeader, Op: "equals", Value: token},
				{Field: "cookie", Key: TokenCookie, Op: "equals", Value: token},
				{Field: "query", Key: TokenQuery, Op: "equals", Value: token}}},
			Then: router.Action{Type: "block", Status: 401, Body: "Kild: this sandbox port is private. API clients send the sandbox's access token in the " + TokenHeader +
				" header (GET /v1/sandboxes/" + id + "/ports gives it). In a browser, open the port from Kild (Sandboxes, Ports, Open), which lets this browser in. " +
				"To make it public, expose it again with public: true.\n"}},
	}
	b, _ := json.Marshal(rs)
	return string(b)
}
