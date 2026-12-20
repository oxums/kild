package tmpl

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	rules "github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Model is what a router's templates render. Field names are the template
// API: admins editing templates rely on them (docs/06-networking.md).
type Model struct {
	Generation uint64
	HTTPPort   int
	HTTPSPort  int
	Bind       string // listen address ("" = all)
	Responder  string // host:port of the component's decision service
	AccessLog  string // the file the router writes JSON access logs to
	StateDir   string // the router's working directory
	Servers    []*Server
	Routes     []*Route
	// PlainSuffixes: TLS hosts ending in these are served over plain HTTP
	// too, with no redirect (plainHttpSuffixes).
	PlainSuffixes []string

	nativeSplit bool // the router renders release splits itself (n/traefik, split.go)
}

// Server is one host on one port: plain HTTP, or HTTPS with its certificate.
type Server struct {
	Host      string
	TLS       bool
	Cert, Key string   // files, when TLS
	Redirect  bool     // TLS, and no plain route for the host: HTTP redirects to HTTPS
	Locations []*Route // longest path prefix first
}

// Route is one route of the table.
type Route struct {
	ID, Name       string // Name: safe as an identifier in any config (letters, digits, _)
	Hosts          []string
	Prefix         string // "/" or "/api"
	Upstreams      []Upstream
	Targets        []Target // other services rules may route to
	TLS            bool     // served over HTTPS (and redirected from HTTP)
	RedirectTo     string   // permanent redirect to this origin, keeping the path
	Websockets     bool
	Sticky         bool
	TimeoutSeconds int
	Auth           bool     // asks the decision service first (rules or maintenance)
	ReqHeaders     []string // request headers the decision service may set or remove
	RespHeaders    []string // response headers it may set
	SetRequest     map[string]string
	SetResponse    map[string]string
	MaxBodyBytes   uint64 // the largest request body (nginx client_max_body_size); 0: none of Kild's own
	Split          *Split // a release in progress (D196, split.go); nil: none
}

// Upstream is one endpoint.
type Upstream struct {
	Addr   string
	Weight int
	Backup bool // draining: only when nothing else answers
}

// Target is another service's upstreams, for route actions.
type Target struct {
	Name, ID  string
	Upstreams []Upstream
	// SetRequest are headers set on requests sent here (an isolate
	// function's X-Kild-Function, D126). The responder sets them, so they
	// are among the route's ReqHeaders: other requests get them removed.
	SetRequest map[string]string
}

// ident makes a config identifier from an id: prefix and the id in hex, so
// it is safe in any config and access logs can name the route again (RouteID).
func ident(prefix, id string) string { return prefix + hex.EncodeToString([]byte(id)) }

// RouteID reads a route id back from a route's Name ("r_<hex>"), ignoring
// anything a template appended after a further "_" or "@" (Traefik's "@file").
func RouteID(name string) string {
	name, _, _ = strings.Cut(name, "@")
	rest, ok := strings.CutPrefix(name, "r_")
	if !ok {
		return ""
	}
	rest, _, _ = strings.Cut(rest, "_")
	b, err := hex.DecodeString(rest)
	if err != nil {
		return ""
	}
	return string(b)
}

func upstreams(eps []*ingressv1.Endpoint) []Upstream {
	var live, draining []Upstream
	for _, e := range eps {
		u := Upstream{Addr: e.Address, Weight: int(max(1, e.Weight))}
		switch e.State {
		case ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR:
			live = append(live, u)
		case ingressv1.EndpointState_ENDPOINT_STATE_DRAINING:
			u.Backup = true
			draining = append(draining, u)
		}
	}
	if len(live) == 0 { // only draining ones: they serve, as a last resort
		for i := range draining {
			draining[i].Backup = false
		}
	}
	return append(live, draining...)
}

func tlsOn(rt *ingressv1.HttpRoute) bool {
	m := rt.GetTls().GetMode()
	return m != ingressv1.TlsMode_TLS_MODE_OFF
}

// headerNames lists the request and response headers rules touch.
func headerNames(rs []rules.Rule) (req, resp []string) {
	seenQ, seenS := map[string]bool{}, map[string]bool{}
	add := func(list *[]string, seen map[string]bool, name string) {
		n := http.CanonicalHeaderKey(name)
		if !seen[n] {
			seen[n] = true
			*list = append(*list, n)
		}
	}
	for _, r := range rs {
		switch r.Then.Type {
		case "headers":
			for _, h := range r.Then.Headers {
				if h.Where == "request" {
					add(&req, seenQ, h.Name)
				} else {
					add(&resp, seenS, h.Name)
				}
			}
		case "cache":
			add(&resp, seenS, "Cache-Control")
		}
	}
	return req, resp
}

// build turns a table into the model. certFor names the files for a TLS host.
func build(s *ingressv1.RouteSnapshot, base Model, certFor func(rt *ingressv1.HttpRoute, host string) (string, string)) Model {
	m := base
	m.Generation = s.GetGeneration()
	servers := map[string]*Server{}
	for _, rt := range s.GetHttpRoutes() {
		rs, _ := rules.Parse([]byte(rt.RulesJson))
		req, resp := headerNames(rs)
		r := &Route{ID: rt.Id, Name: ident("r_", rt.Id), Hosts: rt.Hosts, Prefix: "/" + strings.Trim(rt.PathPrefix, "/"),
			Upstreams: upstreams(rt.Endpoints), TLS: tlsOn(rt), RedirectTo: strings.TrimSuffix(rt.RedirectTo, "/"), Websockets: rt.Websockets, Sticky: rt.Sticky,
			TimeoutSeconds: int((rt.TimeoutMs + 999) / 1000), Auth: len(rs) > 0 || rt.GetMaintenance().GetActive(),
			ReqHeaders: req, RespHeaders: resp, SetRequest: rt.RequestHeaders, SetResponse: rt.ResponseHeaders, MaxBodyBytes: rt.MaxBodyBytes}
		r.Auth = r.Auth || rt.GateJson != "" // the edge gate runs in the decision service (gate.go)
		if gate.HasAccess(rt.GateJson) {     // the access check sets the identity headers, and strips a client's (D199)
			for _, k := range append(slices.Clone(gate.IdentityHeaders), "Authorization") { // a machine token is removed
				if !slices.Contains(r.ReqHeaders, k) {
					r.ReqHeaders = append(r.ReqHeaders, k)
				}
			}
		}
		ids := make([]string, 0, len(rt.RuleTargets))
		for id := range rt.RuleTargets {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			th := rt.RuleTargets[id].GetRequestHeaders()
			r.Targets = append(r.Targets, Target{Name: ident("t_", rt.Id+"|"+id), ID: id, Upstreams: upstreams(rt.RuleTargets[id].GetEndpoints()), SetRequest: th})
			for k := range th {
				if k = http.CanonicalHeaderKey(k); !slices.Contains(r.ReqHeaders, k) {
					r.ReqHeaders = append(r.ReqHeaders, k)
				}
			}
		}
		if r.Split = splitOf(rt, r.Name); r.Split != nil && !m.nativeSplit && r.RedirectTo == "" {
			r.Auth = true // the decision service picks the group (split.go)
			if r.Split.Cookie != "" && !slices.Contains(r.RespHeaders, "Set-Cookie") {
				r.RespHeaders = append(r.RespHeaders, "Set-Cookie")
			}
		}
		m.Routes = append(m.Routes, r)
		for _, h := range rt.Hosts {
			h = strings.ToLower(h)
			key := fmt.Sprint(r.TLS, h)
			sv := servers[key]
			if sv == nil {
				sv = &Server{Host: h, TLS: r.TLS}
				if r.TLS {
					sv.Cert, sv.Key = certFor(rt, h)
				}
				servers[key] = sv
			}
			sv.Locations = append(sv.Locations, r)
		}
	}
	addReserved(s, m.Routes, servers) // the gate's reserved path, once per gated host (gate.go)
	for _, sv := range servers {
		if key := fmt.Sprint(false, sv.Host); sv.TLS && servers[key] == nil && hasSuffix(sv.Host, m.PlainSuffixes) {
			servers[key] = &Server{Host: sv.Host, Locations: slices.Clone(sv.Locations)}
		}
	}
	for _, sv := range servers {
		if sv.TLS && servers[fmt.Sprint(false, sv.Host)] == nil {
			sv.Redirect = true
		}
		slices.SortStableFunc(sv.Locations, func(a, b *Route) int { return len(b.Prefix) - len(a.Prefix) })
		m.Servers = append(m.Servers, sv)
	}
	sort.Slice(m.Servers, func(i, j int) bool {
		if m.Servers[i].Host != m.Servers[j].Host {
			return m.Servers[i].Host < m.Servers[j].Host
		}
		return !m.Servers[i].TLS
	})
	return m
}

// hasSuffix reports whether host ends in one of suffixes (".localhost"), or is one without its dot.
func hasSuffix(host string, suffixes []string) bool {
	for _, s := range suffixes {
		s = strings.ToLower(s)
		if s != "" && (strings.HasSuffix(host, s) || host == strings.TrimPrefix(s, ".")) {
			return true
		}
	}
	return false
}
