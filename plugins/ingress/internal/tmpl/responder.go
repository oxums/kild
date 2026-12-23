package tmpl

import (
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	rules "github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The decision service (D97). Routes with rules or maintenance ask it first,
// through the router's own external-authorization hook: nginx auth_request
// (with error_page to /render for the answer, as oauth2-proxy does), Traefik
// ForwardAuth and Envoy ext_authz (both return a non-2xx answer to the client
// as it is). It runs the same evaluator as the core's "Try a request"
// (core/router.Evaluate), so rules mean the same on every router.
//
// The router tells it the original request in X-Forwarded-Host,
// X-Forwarded-Uri, X-Forwarded-Method and X-Real-Ip (or X-Forwarded-For). On
// "carry on" it answers 200 with:
//   X-Kild-Upstream  the upstream (or a route action's target) to use
//   X-Kild-Uri       the path and query after rewrites
//   nginx:  X-Kild-Req-<i> / X-Kild-Resp-<i>, the final value of the route's
//           i-th rule-touched request / response header ("" removes / adds nothing)
//   others: the request headers by name (Envoy also gets
//           x-envoy-auth-headers-to-remove) and, for Envoy, the response
//           headers by name (so one name cannot be both: n/envoy refuses that)

type routeInfo struct {
	rt    *ingressv1.HttpRoute
	rules []rules.Rule
	model *Route
}

type table struct {
	routes []routeInfo
}

type responder struct {
	table  atomic.Pointer[table]
	certs  *certs
	flavor string // nginx, traefik or envoy: how the client address arrives (gate.go)
}

func (d *responder) set(s *ingressv1.RouteSnapshot, m Model) {
	t := &table{}
	byID := map[string]*Route{}
	for _, r := range m.Routes {
		byID[r.ID] = r
	}
	for _, rt := range s.GetHttpRoutes() {
		rs, _ := rules.Parse([]byte(rt.RulesJson))
		t.routes = append(t.routes, routeInfo{rt: rt, rules: rs, model: byID[rt.Id]})
	}
	d.table.Store(t)
}

// match finds the route for host and path the way the routers do: exact
// host over wildcard, then the longest path prefix.
func (t *table) match(host, path string) *routeInfo {
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	var best *routeInfo
	bestScore := -1
	for i := range t.routes {
		ri := &t.routes[i]
		hostScore := -1
		for _, h := range ri.rt.Hosts {
			h = strings.ToLower(h)
			switch {
			case h == host:
				hostScore = max(hostScore, 2)
			case strings.HasPrefix(h, "*.") && strings.HasSuffix(host, h[1:]):
				hostScore = max(hostScore, 1)
			}
		}
		if hostScore < 0 {
			continue
		}
		prefix := "/" + strings.Trim(ri.rt.PathPrefix, "/")
		if prefix != "/" && path != prefix && !strings.HasPrefix(path, prefix+"/") {
			continue
		}
		if score := hostScore*100000 + len(prefix); score > bestScore {
			best, bestScore = ri, score
		}
	}
	return best
}

func (d *responder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/"):
		if d.certs == nil || !d.certs.HandleChallenge(w, r) {
			http.NotFound(w, r)
		}
	case r.URL.Path == "/auth", r.URL.Path == "/render":
		d.decide(w, r, r.URL.Query().Get("router"), r.URL.Path == "/render")
	case r.URL.Path == "/healthz":
		w.WriteHeader(http.StatusNoContent)
	default: // a route with no endpoints is sent here, and the gate's reserved path
		if !d.reserved(w, r) {
			d.noEndpoints(w, r)
		}
	}
}

// noEndpoints answers a route with nothing to serve as n/caddy does
// (startingResponse, D86): the building page while a deployment is on its
// way, the deploy failed, crashed or paused page, else the starting page.
// 503 with no-store, and Retry-After unless failed; programs get JSON or text.
func (d *responder) noEndpoints(w http.ResponseWriter, r *http.Request) {
	host := firstNonEmpty(r.Header.Get("X-Forwarded-Host"), r.Host)
	var p *ingressv1.RoutePages
	if t := d.table.Load(); t != nil {
		if ri := t.match(host, r.URL.Path); ri != nil {
			p = ri.rt.GetPages()
		}
	}
	retry := p.GetRetryAfterSeconds()
	if retry == 0 {
		retry = 5
	}
	ra := strconv.Itoa(int(retry))
	html, js, text := p.GetDeployingHtml(), `{"error":"not_ready","state":"starting","retryAfter":`+ra+`}`, "Kild: "+host+" has no running deployment yet (starting). Retry in "+ra+" seconds.\n"
	switch {
	case p.GetBuildingHtml() != "":
		st := p.GetBuildingState()
		html, js = p.GetBuildingHtml(), `{"error":"not_ready","state":`+strconv.Quote(st)+`,"retryAfter":`+ra+`}`
		text = "Kild: " + host + " has no running deployment yet (" + st + "). Retry in " + ra + " seconds.\n"
	case p.GetFailedHtml() != "":
		html, ra = p.GetFailedHtml(), ""
		js, text = rules.DownAnswer(p.GetFailedState(), host)
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	if ra != "" {
		h.Set("Retry-After", ra)
	}
	accept := r.Header.Get("Accept")
	switch {
	case html != "" && (p.GetAllClients() && strings.Contains(accept, "text/html") || rules.IsBrowser(r.Header.Get("User-Agent"), accept)):
		h.Set("Content-Type", "text/html; charset=utf-8")
		text = strings.NewReplacer("{{status}}", "503", "{{request_id}}", r.Header.Get("X-Request-Id")).Replace(html)
	case strings.Contains(accept, "json"):
		h.Set("Content-Type", "application/json")
		text = js + "\n"
	default:
		h.Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(w, text)
}

func clientIP(r *http.Request) string {
	if ip := r.Header.Get("X-Real-Ip"); ip != "" {
		return ip
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

var hopHeaders = map[string]bool{"X-Forwarded-Host": true, "X-Forwarded-Uri": true, "X-Forwarded-Method": true, "X-Forwarded-Proto": true,
	"X-Forwarded-For": true, "X-Real-Ip": true, "X-Original-Uri": true, "Content-Length": true}

func (d *responder) decide(w http.ResponseWriter, r *http.Request, router string, render bool) {
	host := firstNonEmpty(r.Header.Get("X-Forwarded-Host"), r.Host)
	// Envoy's ext_authz appends the original path to path_prefix ("/auth?router=envoy&p=").
	_, envoyURI, _ := strings.Cut(r.URL.RawQuery, "&p=")
	uri := firstNonEmpty(r.Header.Get("X-Forwarded-Uri"), r.Header.Get("X-Original-Uri"), envoyURI, "/")
	method := firstNonEmpty(r.Header.Get("X-Forwarded-Method"), r.Method)
	proto := firstNonEmpty(r.Header.Get("X-Forwarded-Proto"), "http")
	u, err := url.ParseRequestURI(uri)
	if err != nil {
		http.Error(w, "Kild: bad request URI", http.StatusBadRequest)
		return
	}
	t := d.table.Load()
	if t == nil {
		http.Error(w, "Kild: the router has no routes yet", http.StatusServiceUnavailable)
		return
	}
	ri := t.match(host, u.Path)
	if ri == nil {
		http.Error(w, "Kild: no route for "+host, http.StatusNotFound)
		return
	}
	ip := clientIP(r)
	headers := map[string]string{}
	for k, v := range r.Header {
		if !hopHeaders[k] {
			headers[k] = strings.Join(v, ", ")
		}
	}
	// Terminal answers: nginx's auth_request only understands 2xx, 401 and
	// 403, so it gets 403 and fetches the real answer from /render.
	answer := func(status int, h http.Header, body, ruleID string) {
		if router == "nginx" && !render {
			w.Header().Set("X-Kild-Rule", ruleID)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		for k, v := range h {
			w.Header()[k] = v
		}
		w.Header().Set("X-Kild-Rule", ruleID)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
	var gateFn rules.GateFunc
	country := ""
	if ri.rt.GateJson != "" { // the edge gate (gate.go): the address it trusts, the country
		ip = trustedIP(d.flavor, r)
		country = edgeGate.Country(ri.rt.GateJson, ip)
		gateFn = edgeGate.Func(ri.rt.Id, ri.rt.GateJson, router == "nginx" && render)
	}
	if m := ri.rt.GetMaintenance(); m.GetActive() {
		if bypassed, redirect := maintenanceBypass(m, r, u, ip, proto); redirect != nil {
			answer(http.StatusFound, redirect, "", "maintenance")
			return
		} else if !bypassed {
			h := http.Header{"Cache-Control": {"no-store"}}
			if m.RetryAfterSeconds > 0 {
				h.Set("Retry-After", strconv.Itoa(int(m.RetryAfterSeconds)))
			}
			body := "Kild: this service is down for maintenance. Try again later.\n"
			if html := ri.rt.GetPages().GetMaintenanceHtml(); html != "" && (ri.rt.GetPages().GetAllClients() && strings.Contains(r.Header.Get("Accept"), "text/html") || rules.IsBrowser(r.Header.Get("User-Agent"), r.Header.Get("Accept"))) {
				body = strings.NewReplacer("{{status}}", "503", "{{request_id}}", r.Header.Get("X-Request-Id")).Replace(html)
				h.Set("Content-Type", "text/html; charset=utf-8")
			} else {
				h.Set("Content-Type", "text/plain; charset=utf-8")
			}
			answer(http.StatusServiceUnavailable, h, body, "maintenance")
			return
		}
	}
	res, err := rules.EvaluateGate(ri.rules, rules.Request{Method: method, URL: proto + "://" + host + uri, Headers: headers, IP: ip, Country: country}, gateFn)
	if err != nil {
		http.Error(w, "Kild: "+err.Error(), http.StatusBadRequest)
		return
	}
	if res.DecidedBy == "" && ri.rt.GateJson != "" { // the later checks: waf, access
		g := rules.GateRequest{Method: method, Host: host, Path: u.EscapedPath(), Query: u.RawQuery, IP: ip, Country: country, Header: r.Header}
		if a := edgeGate.Checks(ri.rt.Id, ri.rt.GateJson, g, country); a != nil && a.Status != 0 {
			res.Outcome, res.DecidedBy, res.Status, res.Body, res.Location = "gate", "gate", a.Status, a.Body, a.Location
			res.ResponseHeaders = a.Headers
		} else if a != nil { // the access check's identity headers (D199); "" leaves one out, so the router removes it
			if res.RequestHeaders == nil {
				res.RequestHeaders = map[string]string{}
			}
			for k, v := range a.Request {
				if v == "" {
					delete(res.RequestHeaders, k)
				} else {
					res.RequestHeaders[k] = v
				}
			}
		}
	}
	switch res.Outcome {
	case "block", "respond", "redirect", "rate_limit", "challenge", "gate":
		h := http.Header{}
		for k, v := range res.ResponseHeaders {
			if v != "" {
				h.Set(k, v)
			}
		}
		if res.Location != "" {
			h.Set("Location", res.Location)
		}
		if h.Get("Content-Type") == "" && res.Body != "" {
			h.Set("Content-Type", "text/plain; charset=utf-8")
		}
		answer(res.Status, h, res.Body, res.DecidedBy)
		return
	}
	out := w.Header()
	up := ""
	var setReq map[string]string   // the chosen target's own headers (D126)
	targetHdr := map[string]bool{} // every target's: only the router sets them, never the client
	if ri.model != nil {
		up = ri.model.Name
		for _, tg := range ri.model.Targets {
			if res.Service != "" && tg.ID == res.Service {
				if len(tg.Upstreams) == 0 { // no router has a backend for it
					answer(http.StatusBadGateway, http.Header{"Content-Type": {"text/plain; charset=utf-8"}, "Retry-After": {"5"}},
						"Kild: the service that a router rule of "+host+" sends this request to has no running deployment right now. Deploy it, or open its logs in Kild to see why it stopped.\n", res.DecidedBy)
					return
				}
				up, setReq = tg.Name, tg.SetRequest
			}
			for k := range tg.SetRequest {
				targetHdr[http.CanonicalHeaderKey(k)] = true
			}
		}
	}
	if ri.model != nil && ri.model.Split != nil && res.Service == "" { // a release split picks the group (split.go, D196)
		if g, cookie := pickSplit(ri.rt, ri.model.Split, r); g != "" {
			up = g
			if cookie != "" {
				if res.ResponseHeaders == nil {
					res.ResponseHeaders = map[string]string{}
				}
				res.ResponseHeaders["Set-Cookie"] = cookie
			}
		}
	}
	out.Set("X-Kild-Upstream", up)
	out.Set("X-Kild-Uri", res.Path)
	var reqNames, respNames []string
	if ri.model != nil {
		reqNames, respNames = ri.model.ReqHeaders, ri.model.RespHeaders
	}
	var removed []string
	for i, name := range reqNames {
		v, ok := res.RequestHeaders[name]
		if targetHdr[name] {
			v, ok = "", false
		}
		for k, tv := range setReq {
			if http.CanonicalHeaderKey(k) == name {
				v, ok = tv, true
			}
		}
		if router == "nginx" {
			out.Set("X-Kild-Req-"+strconv.Itoa(i), v)
			continue
		}
		if ok {
			out.Set(name, v)
		} else {
			removed = append(removed, strings.ToLower(name))
		}
	}
	if router == "envoy" && len(removed) > 0 {
		out.Set("X-Envoy-Auth-Headers-To-Remove", strings.Join(removed, ","))
	}
	for i, name := range respNames {
		v := res.ResponseHeaders[http.CanonicalHeaderKey(name)]
		switch router {
		case "nginx":
			out.Set("X-Kild-Resp-"+strconv.Itoa(i), v)
		case "envoy":
			if v != "" {
				out.Set(name, v) // allowed_client_headers_on_success names them
			}
		}
	}
	w.WriteHeader(http.StatusOK)
}

// maintenanceBypass reports whether the request reaches the app during
// maintenance, or the redirect that sets the team-bypass cookie.
func maintenanceBypass(m *ingressv1.Maintenance, r *http.Request, u *url.URL, ip, proto string) (bool, http.Header) {
	if a, err := netip.ParseAddr(ip); err == nil {
		for _, c := range m.BypassCidrs {
			if p, err := netip.ParsePrefix(rules.NormalizeCIDR(c)); err == nil && p.Contains(a.Unmap()) {
				return true, nil
			}
		}
	}
	sec := m.GetBypassSecret()
	if !rules.ValidBypassSecret(sec) {
		return false, nil
	}
	if c, err := r.Cookie(rules.BypassCookie); err == nil && c.Value == sec {
		return true, nil
	}
	if u.Query().Get(rules.BypassQuery) == sec {
		q := u.Query()
		q.Del(rules.BypassQuery)
		u.RawQuery = q.Encode()
		cookie := rules.BypassCookie + "=" + sec + "; Path=/; HttpOnly; SameSite=Lax"
		if age := m.GetBypassCookieMaxAgeSeconds(); age > 0 {
			cookie += "; Max-Age=" + strconv.Itoa(int(age))
		}
		if proto == "https" {
			cookie += "; Secure"
		}
		return false, http.Header{"Location": {u.RequestURI()}, "Set-Cookie": {cookie}, "Cache-Control": {"no-store"}}
	}
	return false, nil
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
