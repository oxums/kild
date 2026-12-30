package caddy

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/netx"
	rules "github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The router keeps no Caddyfile: every applied snapshot becomes one Caddy JSON
// config (https://caddyserver.com/docs/json/), loaded with caddy.Load, which
// swaps configs gracefully without dropping connections. Caddy then obtains
// and renews certificates itself (CertMagic): hosts under the internal
// suffixes (*.localhost in development) from its own local CA, every other
// host from the ACME CA, which is Let's Encrypt by default or Pebble in tests.

type obj = map[string]any

const accessLogger = "kild" // access logs go to http.log.access.kild

const stickyCookie = "kild_sticky" // names the endpoint a visitor stays on (HttpRoute.sticky)

func dur(ms int) string { return strconv.Itoa(ms) + "ms" }

// internalHost reports whether a host gets its certificate from the local CA.
func (c *Config) internalHost(h string) bool {
	h = strings.ToLower(h)
	for _, s := range c.InternalSuffixes {
		s = strings.ToLower(s)
		if s != "" && (strings.HasSuffix(h, s) || h == strings.TrimPrefix(s, ".")) {
			return true
		}
	}
	return c.PublicIssuer == "internal"
}

// plainHost reports whether a host is also served over plain HTTP, with no
// redirect (plainHttpSuffixes: .localhost, a secure context over http).
func (c *Config) plainHost(h string) bool {
	h = strings.ToLower(h)
	for _, s := range c.PlainHTTPSuffixes {
		s = strings.ToLower(s)
		if s != "" && (strings.HasSuffix(h, s) || h == strings.TrimPrefix(s, ".")) {
			return true
		}
	}
	return false
}

// alsoPlain is the part of a TLS route also served over plain HTTP: its
// hosts under plainHttpSuffixes (nil: none). Caddy puts its HTTP→HTTPS
// redirects after the routes with host matchers, so these win over them.
func (c *Config) alsoPlain(rt *ingressv1.HttpRoute) *ingressv1.HttpRoute {
	var hosts []string
	for _, h := range rt.Hosts {
		if c.plainHost(h) {
			hosts = append(hosts, h)
		}
	}
	if len(hosts) == 0 {
		return nil
	}
	p := proto.Clone(rt).(*ingressv1.HttpRoute)
	p.Hosts = hosts
	return p
}

func tlsOff(rt *ingressv1.HttpRoute) bool {
	return rt.GetTls().GetMode() == ingressv1.TlsMode_TLS_MODE_OFF
}

// liveEndpoints are the endpoints new requests may go to: active (and the
// activator), else draining ones as a last resort.
func liveEndpoints(eps []*ingressv1.Endpoint) []*ingressv1.Endpoint {
	var live, draining []*ingressv1.Endpoint
	for _, e := range eps {
		switch e.State {
		case ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR:
			live = append(live, e)
		case ingressv1.EndpointState_ENDPOINT_STATE_DRAINING:
			draining = append(draining, e)
		}
	}
	if len(live) == 0 {
		return draining
	}
	return live
}

// fallbackEndpoints are a rule target's endpoints in the order to try them,
// and whether to fall back: one live endpoint with draining ones behind it is
// the webhook inspector's recorder in front of the service (D275), and the
// draining ones are tried only when it cannot be reached, as the template
// routers do with backup upstreams. Anything else: liveEndpoints.
func fallbackEndpoints(eps []*ingressv1.Endpoint) ([]*ingressv1.Endpoint, bool) {
	var live, draining []*ingressv1.Endpoint
	for _, e := range eps {
		switch e.State {
		case ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR:
			live = append(live, e)
		case ingressv1.EndpointState_ENDPOINT_STATE_DRAINING:
			draining = append(draining, e)
		}
	}
	if len(live) == 1 && len(draining) > 0 {
		return append(live, draining...), true
	}
	return liveEndpoints(eps), false
}

// withFallback makes a reverse_proxy try its upstreams in order: "first"
// picks the first available one, a failed dial marks it unavailable for
// fallbackFailMillis (passive health check) and the retry picks the next.
func (c *Config) withFallback(rp obj, n int) {
	if rp["handler"] != "reverse_proxy" {
		return
	}
	rp["load_balancing"] = obj{"selection_policy": obj{"policy": "first"}, "retries": n - 1}
	ms := c.FallbackMillis
	if ms <= 0 { // an instance saved before the setting: its schema default
		ms = 10_000
	}
	rp["health_checks"] = obj{"passive": obj{"fail_duration": dur(ms), "max_fails": 1}}
}

// pathMatch turns a prefix into Caddy path patterns: "/api" matches /api and
// /api/..., never /apix.
func pathMatch(prefix string) []string {
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix == "" {
		return nil
	}
	return []string{prefix, prefix + "/*"}
}

func (c *Config) route(rt *ingressv1.HttpRoute) obj {
	match := obj{"host": rt.Hosts}
	if p := pathMatch(rt.PathPrefix); p != nil {
		match["path"] = p
	}
	handle := []any{
		obj{"handler": "log_append", "key": "kild_route", "value": rt.Id},
		obj{"handler": "log_append", "key": "kild_upstream", "value": "{http.reverse_proxy.upstream.hostport}"},
		obj{"handler": "log_append", "key": "kild_upstream_ms", "value": "{http.reverse_proxy.upstream.latency_ms}"},
		obj{"handler": "log_append", "key": "kild_trace", "value": "{http.request.header.traceparent}"},
	}
	if rt.ExposureToken != "" { // before the rules: kild-exposure-strip removes the token
		handle = append(handle, visitorHandler(rt.ExposureToken))
	}
	if rt.Tracing != nil { // after the visitor's address, before whatever may answer (trace.go)
		handle = append(handle, obj{"handler": "kild_trace", "ratio": rt.Tracing.SampleRatio})
	}
	if g := gatePre(rt); g != nil { // body limit, client address, country, the reserved path (gate.go)
		handle = append(handle, g)
	}
	if m := maintenanceHandler(rt); m != nil {
		handle = append(handle, m)
	}
	if rs, err := routeRules(rt); err == nil && len(rs) > 0 { // invalid rules are reported by Validate and left out
		if rr := ruleRoutes(rs, rt); len(rr) > 0 {
			handle = append(handle, obj{"handler": "subroute", "routes": rr})
		}
	}
	if g := gateChecks(rt); g != nil { // the WAF and access checks, after the rules (D197)
		handle = append(handle, g)
	}
	if len(rt.ResponseHeaders) > 0 {
		set := obj{}
		for k, v := range rt.ResponseHeaders {
			set[k] = []string{v}
		}
		handle = append(handle, obj{"handler": "headers", "response": obj{"set": set, "deferred": true}})
	}
	eps := liveEndpoints(rt.Endpoints)
	if rt.RedirectTo != "" {
		handle = append(handle, obj{"handler": "static_response", "status_code": 308,
			"headers": obj{"Location": []string{strings.TrimSuffix(rt.RedirectTo, "/") + "{http.request.uri}"}}})
		return obj{"match": []any{match}, "handle": handle, "terminal": true}
	}
	// A release split picks a deployment first (split.go, D196).
	final := c.splitUpstream(rt, eps)
	if len(rt.RuleTargets) > 0 { // route rules (rules.go) pick another service's upstream
		ids := make([]string, 0, len(rt.RuleTargets))
		for id := range rt.RuleTargets {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		var routes []any
		for _, id := range ids {
			// The target's own headers (an isolate function's X-Kild-Function, D126) replace the route's and the client's.
			eps, fallback := fallbackEndpoints(rt.RuleTargets[id].GetEndpoints())
			up := c.upstream(rt, eps, rt.RuleTargets[id].GetRequestHeaders())
			if fallback {
				c.withFallback(up, len(eps))
			}
			routes = append(routes, obj{"match": []any{obj{"vars": obj{ruleVar: []string{id}}}},
				"handle": []any{up}, "terminal": true})
		}
		final = obj{"handler": "subroute", "routes": append(routes, obj{"handle": []any{final}})}
	}
	handle = append(handle, final)
	return obj{"match": []any{match}, "handle": handle, "terminal": true}
}

// Vars visitorHandler sets for the upstream's forwarding headers.
const (
	visitorIPVar    = "kild_visitor_ip"
	visitorProtoVar = "kild_visitor_proto"
)

// visitorHandler keeps, for the upstream's headers, the visitor's address and
// scheme (D142): the peer's, like Caddy's own X-Forwarded-For, unless the
// request carries the route's exposure token, then the ones the exposure's
// origin front reported (X-Kild-Client-Ip, X-Forwarded-Proto). Without the
// token those headers are never read, so a request sent straight to the
// router can't choose its address.
func visitorHandler(token string) obj {
	valid := rules.Cond{Field: "header", Key: rules.ExposureHeader, Op: "equals", Value: token}
	when := func(c rules.Cond) []any {
		return []any{obj{"expression": celCond(rules.Cond{All: []rules.Cond{valid, c}})}}
	}
	return obj{"handler": "subroute", "routes": []any{
		obj{"handle": []any{obj{"handler": "vars", visitorIPVar: "{http.request.remote.host}", visitorProtoVar: "{http.request.scheme}"}}},
		obj{"match": when(rules.Cond{Field: "header", Key: rules.ClientIPHeader, Op: "exists"}),
			"handle": []any{obj{"handler": "vars", visitorIPVar: "{http.request.header." + rules.ClientIPHeader + "}"}}},
		obj{"match": when(rules.Cond{Field: "header", Key: "X-Forwarded-Proto", Op: "in", Values: []string{"http", "https"}}),
			"handle": []any{obj{"handler": "vars", visitorProtoVar: "{http.request.header.X-Forwarded-Proto}"}}},
	}}
}

// upstreamHeaders is what the proxy changes on the request: on an exposure
// route the visitor's forwarding headers (visitorHandler; reverse_proxy's
// header_up runs after it sets its own, so these win), then the route's
// headers, then extra; with timing, the answer's Server-Timing entries
// (D168: reverse_proxy runs response header operations once the upstream's
// latency is known). Nil: nothing.
func upstreamHeaders(rt *ingressv1.HttpRoute, extra map[string]string, timing bool) obj {
	req, set := obj{}, obj{}
	var out obj
	if timing { // add, not set: the service's own entries stay
		out = obj{"response": obj{"add": obj{"Server-Timing": []string{
			"kild-router;dur={http.request.duration_ms}", "kild-upstream;dur={http.reverse_proxy.upstream.latency_ms}"}}}}
	}
	if rt.ExposureToken != "" {
		ip := []string{"{http.vars." + visitorIPVar + "}"}
		set["X-Forwarded-For"], set["X-Real-Ip"], set["X-Forwarded-Proto"] = ip, ip, []string{"{http.vars." + visitorProtoVar + "}"}
		req["delete"] = []string{rules.ClientIPHeader, rules.ExposureHeader}
	} else if rt.CoreStream { // the address behind trusted proxies, not the last proxy's
		ip := []string{"{http.vars." + caddyhttp.ClientIPVarKey + "}"}
		set["X-Forwarded-For"], set["X-Real-Ip"] = ip, ip
	}
	for _, m := range []map[string]string{rt.RequestHeaders, extra} {
		for k, v := range m {
			set[k] = []string{v}
		}
	}
	if len(set) == 0 {
		return out
	}
	req["set"] = set
	if out == nil {
		out = obj{}
	}
	out["request"] = req
	return out
}

// coreStreamDelay keeps a core_stream route's upgraded connections open after
// a reload replaced their proxy handler. The core closes them (its idle
// timeout, a revoked address, its own stop), so this only has to be longer
// than any of them lasts.
const coreStreamDelay = "8760h"

// upstream is where a request ends: the endpoints, or a page when there are
// none. extra: request headers that replace the route's.
func (c *Config) upstream(rt *ingressv1.HttpRoute, eps []*ingressv1.Endpoint, extra map[string]string) obj {
	if len(eps) == 0 {
		if p := rt.GetPages(); p.GetBuildingHtml() != "" || p.GetFailedHtml() != "" || p.GetDeployingHtml() != "" {
			return startingResponse(p)
		}
		return obj{"handler": "static_response", "status_code": 502, "headers": obj{"Content-Type": []string{"text/plain; charset=utf-8"}, "Retry-After": []string{"5"}},
			"body": "Kild: {http.request.host} has no running deployment right now. Deploy the service, or open its logs in Kild to see why it stopped.\n"}
	}
	ups := make([]any, len(eps))
	weighted := false
	weights := make([]int, len(eps))
	for i, e := range eps {
		ups[i] = obj{"dial": e.Address}
		weights[i] = int(max(1, e.Weight))
		weighted = weighted || e.Weight > 1
	}
	transport := obj{"protocol": "http", "dial_timeout": dur(c.DialTimeoutMillis)}
	if rt.TimeoutMs > 0 {
		transport["response_header_timeout"] = dur(int(rt.TimeoutMs))
	}
	rp := obj{"handler": "reverse_proxy", "upstreams": ups, "transport": transport}
	if rt.CoreStream { // without it a reload (any route change) closes every upgraded connection
		rp["stream_close_delay"] = coreStreamDelay
	}
	switch {
	case rt.Sticky:
		rp["load_balancing"] = obj{"selection_policy": obj{"policy": "cookie", "name": stickyCookie}}
	case weighted:
		rp["load_balancing"] = obj{"selection_policy": obj{"policy": "weighted_round_robin", "weights": weights}}
	default:
		rp["load_balancing"] = obj{"selection_policy": obj{"policy": "round_robin"}}
	}
	if rt.Failover != nil {
		if !weighted {
			weights = nil
		}
		c.failover(rp, rt.Failover, len(eps), weights, rt.Sticky)
	}
	if h := upstreamHeaders(rt, extra, (c.ServerTiming == nil || *c.ServerTiming) && !rt.NoServerTiming); h != nil {
		rp["headers"] = h
	}
	if h := appBadGateway(rt); h != nil {
		rp["handle_response"] = []any{h}
	}
	return rp
}

// appBadGateway serves the upstream-error page when the app itself answers
// 502 (its own proxy lost its backend), as Cloudflare serves its error page
// for an origin's 502 instead of the origin's body. Clients the page is not
// for get the app's response unchanged (copy_response_headers, copy_response:
// https://caddyserver.com/docs/json/apps/http/servers/routes/handle/reverse_proxy/handle_response/).
func appBadGateway(rt *ingressv1.HttpRoute) obj {
	html := rt.GetPages().GetUpstreamErrorHtml()
	if html == "" {
		return nil
	}
	return obj{"match": obj{"status_code": []int{502}}, "routes": []any{
		obj{"match": []any{pageMatch(rt.GetPages().GetAllClients())}, "handle": []any{htmlResponse(502, html, "502", 0)}, "terminal": true},
		obj{"handle": []any{obj{"handler": "copy_response_headers"}, obj{"handler": "copy_response"}}},
	}}
}

// startingResponse answers a route with nothing to serve: the building page
// while a deployment is on its way, the deploy failed page when the newest
// one failed, else the starting page. 503 with no-store, and Retry-After
// unless the deploy failed (RFC 9110 §15.6.4, §10.2.3).
func startingResponse(p *ingressv1.RoutePages) obj {
	retry := p.GetRetryAfterSeconds()
	if retry == 0 {
		retry = 5
	}
	ra := strconv.Itoa(int(retry))
	a := answer{status: 503, statusText: "503", retry: retry}
	switch {
	case p.GetBuildingHtml() != "":
		st := p.GetBuildingState()
		a.html = p.GetBuildingHtml()
		a.json = `{"error":"not_ready","state":` + strconv.Quote(st) + `,"retryAfter":` + ra + `}`
		a.text = "Kild: {http.request.host} has no running deployment yet (" + literal(st) + "). Retry in " + ra + " seconds.\n"
	case p.GetFailedHtml() != "":
		a.html, a.retry = p.GetFailedHtml(), 0
		a.json, a.text = rules.DownAnswer(p.GetFailedState(), "{http.request.host}")
	default:
		a.html = p.GetDeployingHtml()
		a.json = `{"error":"not_ready","state":"starting","retryAfter":` + ra + `}`
		a.text = "Kild: {http.request.host} has no running deployment yet (starting). Retry in " + ra + " seconds.\n"
	}
	return negotiate(a, p.GetAllClients())
}

// answer is a response with a page for people and plain bodies for programs.
type answer struct {
	status           int
	html, statusText string // the page and its {{status}}
	retry            uint32 // Retry-After; 0: none
	json, text       string // json: raw (escaped here), "" to skip; text: may hold Caddy placeholders
}

// pageMatch matches the requests that get Kild's pages (D86): browsers
// loading a page (core/router.IsBrowser: Accept names text/html, a browser
// User-Agent that is no bot or HTTP library), or with all any request whose
// Accept names text/html.
func pageMatch(all bool) obj {
	m := obj{"header": obj{"Accept": []string{"*text/html*"}}}
	if !all {
		m["header_regexp"] = obj{"User-Agent": obj{"pattern": rules.BrowserUA}}
		m["not"] = []any{obj{"header_regexp": obj{"User-Agent": obj{"pattern": rules.NotBrowserUA}}}}
	}
	return m
}

// negotiate answers with the page (pageMatch), else JSON to clients that
// accept it, else a line of text: what they get with no page configured.
func negotiate(a answer, all bool) obj {
	plain := func(ctype, body string) obj {
		h := obj{"Content-Type": []string{ctype}, "Cache-Control": []string{"no-store"}}
		if a.retry > 0 {
			h["Retry-After"] = []string{strconv.Itoa(int(a.retry))}
		}
		return obj{"handler": "static_response", "status_code": a.status, "headers": h, "body": body}
	}
	var routes []any
	if a.html != "" {
		routes = append(routes, obj{"match": []any{pageMatch(all)}, "handle": []any{htmlResponse(a.status, a.html, a.statusText, a.retry)}, "terminal": true})
	}
	if a.json != "" {
		routes = append(routes, obj{"match": []any{obj{"header": obj{"Accept": []string{"*json*"}}}}, "handle": []any{plain("application/json", literal(a.json)+"\n")}, "terminal": true})
	}
	return obj{"handler": "subroute", "routes": append(routes, obj{"handle": []any{plain("text/plain; charset=utf-8", a.text)}, "terminal": true})}
}

// errorRoute serves the route's error page when proxying fails (the app
// refused, crashed or timed out): the waking page while it sleeps behind the
// activator, else the upstream-error page.
func errorRoute(rt *ingressv1.HttpRoute) obj {
	html := rt.GetPages().GetUpstreamErrorHtml()
	eps := liveEndpoints(rt.Endpoints)
	if len(eps) > 0 && eps[0].State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR && rt.GetPages().GetWakingHtml() != "" {
		html = rt.GetPages().GetWakingHtml()
	}
	if html == "" {
		return nil
	}
	match := pageMatch(rt.GetPages().GetAllClients()) // others get the proxy's own error, as with no page
	match["host"] = rt.Hosts
	if p := pathMatch(rt.PathPrefix); p != nil {
		match["path"] = p
	}
	h := htmlResponse(0, html, "{http.error.status_code}", 0)
	h["status_code"] = "{http.error.status_code}"
	return obj{"match": []any{match}, "handle": []any{h}, "terminal": true}
}

// certNames are the SANs of a PEM chain's leaf (nil when unreadable).
func certNames(chain string) []string {
	b, _ := pem.Decode([]byte(chain))
	if b == nil {
		return nil
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil
	}
	return c.DNSNames
}

// notFound answers hosts no route claims, instead of an empty response:
// Kild's not found page for browsers, one line of text for everything else.
// No project owns the host, so router.pages.browsers_only does not apply.
var notFound = obj{"handle": []any{negotiate(answer{status: 404, html: rules.NotFoundPage(), statusText: "404",
	text: "Kild: no service is published at {http.request.host}. Add this domain in a service's Settings → Networking.\n"}, false)}}

// sortRoutes puts the most specific routes first: exact hosts before
// wildcards, longer path prefixes before shorter ones.
func sortRoutes(rs []*ingressv1.HttpRoute) []*ingressv1.HttpRoute {
	out := append([]*ingressv1.HttpRoute(nil), rs...)
	wild := func(r *ingressv1.HttpRoute) bool {
		for _, h := range r.Hosts {
			if strings.HasPrefix(h, "*") {
				return true
			}
		}
		return false
	}
	sort.SliceStable(out, func(i, j int) bool {
		if wi, wj := wild(out[i]), wild(out[j]); wi != wj {
			return wj
		}
		return len(strings.TrimSuffix(out[i].PathPrefix, "/")) > len(strings.TrimSuffix(out[j].PathPrefix, "/"))
	})
	return out
}

// caddyJSON renders the whole Caddy config for a snapshot.
func (c *Config) caddyJSON(snap *ingressv1.RouteSnapshot, storage string) ([]byte, error) {
	var secure, plain, secureErr, plainErr []any
	var internal, public, provided []string
	var noALPN []string // public hosts whose challenge may reach another machine's router (TlsPolicy.no_tls_alpn)
	var pushed []string // hosts whose certificate the core sends (pushed.go)
	var hosts []string  // every host with TLS
	several := slices.ContainsFunc(snap.GetHttpRoutes(), func(rt *ingressv1.HttpRoute) bool { return rt.GetTls().GetNoTlsAlpn() })
	passes := passesChallenges(snap) // this router asks for no certificate itself
	var loaded []any                 // uploaded certificates (TLS provided)
	var dnsp dnsPlan                 // certificates through DNS-01 (dns01.go)
	seen := map[string]bool{}
	for _, rt := range sortRoutes(snap.GetHttpRoutes()) {
		er := errorRoute(rt)
		if tlsOff(rt) {
			plain = append(plain, c.route(rt))
			if er != nil {
				plainErr = append(plainErr, er)
			}
			continue
		}
		secure = append(secure, c.route(rt))
		if er != nil {
			secureErr = append(secureErr, er)
		}
		if p := c.alsoPlain(rt); p != nil {
			plain = append(plain, c.route(p))
			if er := errorRoute(p); er != nil {
				plainErr = append(plainErr, er)
			}
		}
		var names []string // what the uploaded certificate covers; other hosts keep automatic certificates
		if rt.GetTls().GetMode() == ingressv1.TlsMode_TLS_MODE_PROVIDED {
			names = certNames(rt.GetTls().GetCertificatePem())
		}
		if len(names) > 0 {
			loaded = append(loaded, obj{"certificate": rt.GetTls().GetCertificatePem(), "key": rt.GetTls().GetPrivateKeyPem(), "tags": []string{"kild:" + rt.Id}})
		}
		for _, h := range rt.Hosts {
			if seen[h] {
				continue
			}
			seen[h] = true
			hosts = append(hosts, h)
			if pushedHost(snap, rt, h) {
				pushed = append(pushed, h)
				continue
			}
			if taken, skip := dnsp.add(rt, h); taken {
				if skip {
					provided = append(provided, h) // a wildcard certificate serves it
				}
				continue
			}
			if rules.Covers(names, h) {
				provided = append(provided, h) // the uploaded certificate serves it; never ACME (as on Fly.io, uploaded wins)
			} else if c.internalHost(h) {
				internal = append(internal, h)
			} else if rt.GetTls().GetNoTlsAlpn() {
				noALPN = append(noALPN, h)
			} else {
				public = append(public, h)
			}
		}
	}
	sniInternal, sniPublic, sni := c.sniHosts(snap, seen, dnsp.wildcards)
	switch {
	case passes:
		names := slices.Concat(sniInternal, sniPublic)
		pushed, hosts = append(pushed, names...), append(hosts, names...)
		sniInternal, sniPublic = nil, nil
	case several: // an L4Route has no TlsPolicy; the machines that answer for its name are the same
		noALPN = append(noALPN, sniPublic...)
	default:
		public = append(public, sniPublic...)
	}
	internal = append(internal, sniInternal...)
	// Caddy leaves its redirects out where it manages no certificate, so a table with pushed ones brings its own.
	redirects := len(hosts) > 0 && (passes || len(pushed) > 0)
	if redirects {
		plain = append(plain, httpsRedirect(hosts))
	}
	if passes && len(hosts) > 0 {
		plain = slices.Insert(plain, 0, any(c.challengeRoute(hosts, snap.ChallengeUpstream)))
	}
	listen := func(port int) []string {
		if c.BindHost == "" { // two sockets, not one dual-stack [::]: WSL's relay mirrors that on ::1 only (core/netx)
			out := []string{"tcp4/0.0.0.0:" + strconv.Itoa(port)}
			if netx.HasIPv6() {
				out = append(out, "tcp6/[::]:"+strconv.Itoa(port))
			}
			return out
		}
		return []string{net.JoinHostPort(c.BindHost, strconv.Itoa(port))}
	}
	servers := obj{}
	if len(secure) > 0 || sni {
		srv := obj{"listen": listen(c.HTTPSPort), "routes": append(secure, notFound), "logs": obj{"default_logger_name": accessLogger}}
		if sni { // TCP by server name (l4tls.go), after Caddy's TLS listener as every wrapper is by default; the policy keeps TLS on when no HTTP host has a certificate
			srv["listener_wrappers"] = []any{obj{"wrapper": "kild_sni", "handshake_ms": c.TLSHandshakeMillis}}
			srv["tls_connection_policies"] = []any{obj{}}
		}
		if len(secureErr) > 0 {
			srv["errors"] = obj{"routes": secureErr}
		}
		auto := obj{}
		if skip := slices.Concat(provided, pushed); passes {
			auto["disable_certificates"] = true
		} else if len(skip) > 0 {
			auto["skip_certificates"] = skip
		}
		if redirects {
			auto["disable_redirects"] = true
		}
		if len(auto) > 0 {
			srv["automatic_https"] = auto
		}
		servers["kild_https"] = srv
	}
	if len(plain) > 0 {
		srv := obj{"listen": listen(c.HTTPPort), "routes": append(plain, notFound), "logs": obj{"default_logger_name": accessLogger}}
		if len(plainErr) > 0 {
			srv["errors"] = obj{"routes": plainErr}
		}
		servers["kild_http"] = srv
	}
	var policies []any
	if len(internal) > 0 {
		policies = append(policies, obj{"subjects": internal, "issuers": []any{obj{"module": "internal"}}})
	}
	acme := obj{"module": "acme", "ca": c.ACMECA}
	if c.ACMEEmail != "" {
		acme["email"] = c.ACMEEmail
	}
	if c.ACMETrustedRoots != "" {
		acme["trusted_roots_pem_files"] = []string{c.ACMETrustedRoots}
	}
	policies = append(policies, dnsp.policies(acme)...)
	if len(public) > 0 {
		policies = append(policies, obj{"subjects": public, "issuers": []any{acme}})
	}
	if len(noALPN) > 0 {
		http01 := maps.Clone(acme)
		http01["challenges"] = obj{"tls-alpn": obj{"disabled": true}}
		policies = append(policies, obj{"subjects": noALPN, "issuers": []any{http01}})
	}
	if passes { // the only policy, for every name: nothing here can ask for a certificate
		policies = []any{pushedPolicy(nil)}
	} else if len(pushed) > 0 {
		policies = append(policies, pushedPolicy(pushed))
	}
	apps := obj{}
	if !passes { // a node has no CA of its own: certificates of internal hosts come from the core's
		apps["pki"] = obj{"certificate_authorities": obj{"local": obj{"install_trust": c.InstallTrust, "name": "Kild Local CA"}}}
	}
	if len(servers) > 0 {
		h := obj{"http_port": c.HTTPPort, "https_port": c.HTTPSPort, "servers": servers}
		if c.GraceMillis > 0 { // Caddy's default waits forever for requests of the previous config
			h["grace_period"] = strconv.Itoa(c.GraceMillis) + "ms"
		}
		apps["http"] = h
	}
	if len(policies) > 0 || len(loaded) > 0 {
		t := obj{}
		if len(policies) > 0 {
			auto := obj{"policies": policies}
			if len(pushed) > 0 || passes {
				auto["on_demand"] = obj{"permission": obj{"module": "kild_never"}}
			}
			t["automation"] = auto
		}
		certs := obj{}
		if len(loaded) > 0 {
			certs["load_pem"] = loaded
		}
		if names := slices.Concat(dnsp.wildcards, sniInternal, sniPublic); len(names) > 0 {
			certs["automate"] = names
		}
		if len(certs) > 0 {
			t["certificates"] = certs
		}
		apps["tls"] = t
	}
	cfg := obj{
		"admin":   obj{"disabled": true, "config": obj{"persist": false}},
		"storage": obj{"module": "file_system", "root": storage},
		"logging": obj{"logs": obj{
			"default": obj{"writer": obj{"output": "kild", "stream": "log"}, "encoder": obj{"format": "json"}, "level": c.LogLevel,
				"exclude": []string{"http.log.access." + accessLogger}},
			"access": obj{"writer": obj{"output": "kild", "stream": "access"}, "encoder": obj{"format": "json"},
				"include": []string{"http.log.access." + accessLogger}},
		}},
		"apps": apps,
	}
	out, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("render the Caddy config: %w", err)
	}
	return out, nil
}
