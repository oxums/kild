package deploy

import (
	"context"
	"fmt"
	"net"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Kild through a tunnel (D138): Kild's own dashboard and API served at a
// name through an exposure (n/cf, n/ts), next to the address it listens on.
// The name is a route like any other exposure route (D88): the router gets
// it TLS-off and tagged with the exposure, the exposure gets a copy and
// forwards to the router, so the exposure-only guard (D126), the exposure's
// checks and its status reporting apply unchanged. Its one endpoint is the
// server's tunnel door (SelfEndpoint): a loopback listener only routers are
// told about, which is how the server knows a request came through a tunnel
// (core/api/ops_publish_kild.go).

var (
	SetSelfHosts = config.NewString("net.publish.kild.hosts", "", config.GroupOf("Networking"), config.IsDangerous(),
		config.Desc("Also serve Kild through", "Where Kild's own dashboard and API are served besides server.http.listen: <exposure instance id>=<name>, separated by commas "+
			"(an n/cf instance and a name in its zone, like kild.apps.example.com; an n/ts instance and a name on the tailnet, like kild-host.tail1234.ts.net). "+
			"The sign-in page is then reachable from wherever that exposure is: the internet for Cloudflare Tunnel (put Cloudflare Access in front), the tailnet for Tailscale (the internet with Funnel). "+
			"Set it in Settings › Networking › Publishing, which checks the name first. Empty: Kild answers only on its own address."))
	SetSelfBind = config.NewString("net.publish.kild.bind", "127.0.0.1", config.GroupOf("Networking"), config.IsAdvanced(),
		config.Desc("Tunnel door address", "Address Kild's tunnel door listens on (on a free port): the router sends the names of net.publish.kild.hosts here, and only requests arriving on it are treated as coming through a tunnel "+
			"(HTTPS cookies, the visitor's address from Cloudflare or Tailscale). Change it only when the router runs on another machine: it must be reachable from the router and from nothing else."))
	SetSelfTimeout = config.NewDuration("net.publish.kild.timeout", 0, config.GroupOf("Networking"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 3_600_000),
		config.Desc("Tunnel door upstream timeout", "Request timeout the router applies to Kild's own dashboard and API served through a tunnel. 0: the router's default. Raise it if log streams stop early."))
)

// SelfEndpoint is where routers send Kild's own names: the address of the
// server's tunnel door, opening it if need be (core/api sets it). An error
// says why it can't listen and how to fix it.
var SelfEndpoint func() (string, error)

// SelfHost is one name Kild itself is served at, through one exposure.
type SelfHost struct {
	Via  string `json:"via" doc:"The exposure instance id."`
	Host string `json:"host"`
}

// SelfRouteID is the id of Kild's own route through an exposure.
func SelfRouteID(via string) string { return "kild:x:" + via }

// NormalSelfHost turns what someone typed (a URL, upper case, a trailing dot)
// into a bare host name.
func NormalSelfHost(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if _, rest, ok := strings.Cut(s, "://"); ok {
		s = rest
	}
	s, _, _ = strings.Cut(s, "/")
	return strings.Trim(s, ".")
}

// ParseSelfHosts reads net.publish.kild.hosts. Entries that are not
// <id>=<host> are left out, and an exposure keeps its first name.
func ParseSelfHosts(s string) []SelfHost {
	var out []SelfHost
	seen := map[string]bool{}
	for part := range strings.SplitSeq(s, ",") {
		via, host, ok := strings.Cut(part, "=")
		via, host = strings.TrimSpace(via), NormalSelfHost(host)
		if !ok || via == "" || host == "" || seen[via] {
			continue
		}
		seen[via] = true
		out = append(out, SelfHost{Via: via, Host: host})
	}
	return out
}

// FormatSelfHosts is the setting's value for hosts.
func FormatSelfHosts(hosts []SelfHost) string {
	parts := make([]string, len(hosts))
	for i, h := range hosts {
		parts[i] = h.Via + "=" + h.Host
	}
	return strings.Join(parts, ", ")
}

// SelfHosts is net.publish.kild.hosts in effect.
func (e *Engine) SelfHosts() []SelfHost {
	return ParseSelfHosts(SetSelfHosts.Get(e.cfg, config.Instance))
}

// SelfProblem is why the last route sync left Kild's route out of an
// exposure ("" when it is in, or the exposure serves no name of Kild's).
func (e *Engine) SelfProblem(via string) string {
	e.pub.mu.Lock()
	defer e.pub.mu.Unlock()
	return e.pub.self[via]
}

// selfRouter is the router Kild's own routes go to: the one a new service
// would get. The exposures forward to it.
func (e *Engine) selfRouter(ctx context.Context) (string, error) {
	id, _, err := e.resolve(ctx, config.Instance, nil, &domain.Resource{}, KindIngress)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", &PublishError{Code: "no_router", Msg: "No router is set up, and Cloudflare Tunnel and Tailscale hand every request to the router, so Kild can't be served through them. " +
			"Enable a router in Settings › Components (n/caddy is the built-in one), or mark one as the default if there are several."}
	}
	return id, nil
}

func selfEndpoint() (string, error) {
	if SelfEndpoint == nil {
		return "", &PublishError{Code: "no_door", Msg: "This server runs without the tunnel door (API only), so it can't be served through a tunnel."}
	}
	addr, err := SelfEndpoint()
	if err != nil {
		return "", &PublishError{Code: "no_door", Msg: err.Error()}
	}
	return addr, nil
}

// hostOwner is the route of tables that already serves host ("" when none
// does), leaving Kild's own routes out.
func hostOwner(tables map[string]*ingressv1.RouteSnapshot, host string) *ingressv1.HttpRoute {
	for _, t := range tables {
		for _, r := range t.HttpRoutes {
			if strings.HasPrefix(r.Id, "kild:x:") {
				continue
			}
			for _, h := range r.Hosts {
				if strings.EqualFold(h, host) {
					return r
				}
			}
		}
	}
	return nil
}

func takenBy(host string, r *ingressv1.HttpRoute, meta map[string]RouteMeta) string {
	who := "another route (" + r.Id + ", a sandbox port or a function)"
	if m, ok := meta[r.ResourceId]; ok && m.Name != "" {
		who = "the service “" + m.Name + "”"
	}
	return fmt.Sprintf("%s is already published by %s, and a name goes to one place only. Pick another name for Kild (like kild-%s), or remove that domain first.", host, who, host)
}

// addSelfRoutes adds Kild's own names to the router's table, one route per
// exposure, tagged with it. It runs after the claim pass and before the
// guard, so the exposure-only rule covers them too. A name that can't be
// served is left out and SelfProblem says why.
func (e *Engine) addSelfRoutes(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, exposures map[string]bool, meta map[string]RouteMeta) {
	hosts := e.SelfHosts()
	problems := map[string]string{}
	defer func() {
		e.pub.mu.Lock()
		e.pub.self = problems
		e.pub.mu.Unlock()
	}()
	if len(hosts) == 0 {
		return
	}
	router, err := e.selfRouter(ctx)
	if err == nil && tables[router] == nil {
		err = &PublishError{Code: "no_router", Msg: fmt.Sprintf("The router %s is disabled, and Cloudflare Tunnel and Tailscale hand every request to it, so Kild can't be served through them. Enable it in Settings › Components.", router)}
	}
	var addr string
	if err == nil {
		addr, err = selfEndpoint()
	}
	used := map[string]string{} // Kild's own names so far → the exposure
	for _, h := range hosts {
		switch {
		case !exposures[h.Via]:
			problems[h.Via] = fmt.Sprintf("The exposure %s is disabled or was deleted, so %s is not published. Enable it in Settings › Components, or turn this off in Settings › Networking › Publishing.", h.Via, h.Host)
		case err != nil:
			problems[h.Via] = err.Error()
		case used[h.Host] != "":
			problems[h.Via] = fmt.Sprintf("%s is already Kild's name through %s, and a name goes through one exposure only. Pick another name here.", h.Host, used[h.Host])
		default:
			if o := hostOwner(tables, h.Host); o != nil {
				problems[h.Via] = takenBy(h.Host, o, meta)
				continue
			}
			used[h.Host] = h.Via
			tables[router].HttpRoutes = append(tables[router].HttpRoutes, &ingressv1.HttpRoute{
				Id: SelfRouteID(h.Via), Hosts: []string{h.Host}, Websockets: true, Exposure: h.Via, CoreStream: true, // TCP addresses and kild connect run through it (D325)
				Tls:       &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF},
				TimeoutMs: uint32(SetSelfTimeout.Get(e.cfg, config.Instance).Milliseconds()),
				Endpoints: []*ingressv1.Endpoint{{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}},
			})
		}
	}
}

// CheckSelf says why Kild can't be served at host through the exposure via
// (nil: it can), without changing anything: the name's shape, the exposure,
// the router and the tunnel door, a route that already has the name, and the
// exposure's own rules (n/cf: inside the zone, not the apex, one level deep
// or under the wildcard; n/ts: one label on the tailnet).
func (e *Engine) CheckSelf(ctx context.Context, via, host string) error {
	bad := func(code, msg string) error { return &PublishError{Code: code, Msg: msg} }
	switch {
	case host == "":
		return bad("host_required", "No name was given, so there is nothing to serve Kild at. Type one, like kild.apps.example.com.")
	case strings.HasPrefix(host, "*"):
		return bad("host_wildcard", fmt.Sprintf("%s is a wildcard, and Kild's dashboard is served at one name. Use a single name, like kild%s.", host, strings.TrimPrefix(host, "*")))
	case net.ParseIP(host) != nil || strings.Contains(host, ":"):
		return bad("host_invalid", fmt.Sprintf("%s is an address or has a port, and a tunnel publishes names only (it always answers on 443). Use a DNS name, like kild.apps.example.com.", host))
	case !validHostName(host):
		return bad("host_invalid", fmt.Sprintf("%s is not a DNS name: labels are letters, digits and dashes (not at either end), up to 63 each and 253 in all. Use a name like kild.apps.example.com.", host))
	}
	insts, err := e.comps.Instances(ctx, KindIngress)
	if err != nil {
		return err
	}
	var ci *domain.ComponentInstance
	for _, c := range insts {
		if c.ID == via {
			ci = c
		}
	}
	switch {
	case ci == nil || !IsExposure(ci):
		return bad("publish_via_missing", fmt.Sprintf("%q is not an n/cf or n/ts instance (it may have been deleted), so Kild can't be served through it. Pick one from GET /v1/publishing/kild.", via))
	case !ci.Enabled:
		return bad("publish_unavailable", fmt.Sprintf("%s %s is disabled, so it publishes nothing. Enable it in Settings › Components first.", ci.Component, ci.Name))
	}
	for _, h := range e.SelfHosts() {
		if h.Host == host && h.Via != via {
			return bad("host_taken", fmt.Sprintf("%s is already Kild's name through %s, and a name goes through one exposure only. Pick another name here.", host, h.Via))
		}
	}
	if _, err := e.selfRouter(ctx); err != nil {
		return err
	}
	addr, err := selfEndpoint()
	if err != nil {
		return err
	}
	tables, meta, _, err := e.routeTables(ctx)
	if err != nil {
		return err
	}
	if o := hostOwner(tables, host); o != nil {
		return bad("host_taken", takenBy(host, o, meta))
	}
	in, err := e.comps.Ingress(via)
	if err != nil {
		return bad("publish_unavailable", fmt.Sprintf("%s %s is not running (%v), so it can't check or publish the name. Open it in Settings › Components for its state and logs.", ci.Component, ci.Name, err))
	}
	cctx, cancel := context.WithTimeout(ctx, SetPublishCheckTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	res, err := in.Validate(cctx, connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{{
		Id: SelfRouteID(via), Hosts: []string{host}, Websockets: true, Exposure: via, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF},
		Endpoints: []*ingressv1.Endpoint{{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}},
	}}}}))
	if err != nil {
		return bad("publish_unavailable", fmt.Sprintf("%s %s did not answer the check (%v). Open it in Settings › Components for its state and logs, then try again.", ci.Component, ci.Name, err))
	}
	if errs := res.Msg.GetDiagnostics().GetErrors(); len(errs) > 0 {
		return bad("host_"+errs[0].Code, errs[0].Message)
	}
	return nil
}

// validHostName reports a DNS name of plain labels (no wildcard).
func validHostName(h string) bool {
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
