package caddy

import (
	"fmt"
	"strconv"
	"strings"

	rules "github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Router rules (core/router, D27/D62) compiled to Caddy JSON. Every condition
// becomes one CEL expression matcher (https://caddyserver.com/docs/caddyfile/matchers#expression),
// so And/Or/Not nest exactly as stored; a redirect or rewrite pattern is a
// path_regexp matcher named "kild" whose groups are {http.regexp.kild.N}. The
// rules run in a subroute in order: terminal actions are static responses on
// a terminal route; headers, cache, rewrite and route are middleware on a
// non-terminal one, so later rules see the request they left. Text a user
// wrote is escaped for Caddy's replacer (\{ \}) so it can never read
// placeholders (a body echoing {http.request.header.Cookie}).

// ruleFields and ruleActions are what n/caddy compiles. country, rate_limit
// and challenge run through the edge gate (gate.go): the core gives a route
// that uses them a gate config.
var (
	ruleFields  = []string{"path", "host", "method", "query", "header", "cookie", "ip", "country", "user_agent"}
	ruleActions = []string{"block", "redirect", "respond", "rewrite", "headers", "cache", "route", "rate_limit", "challenge"}
)

const ruleVar = "kild_service" // set by route actions, read by the proxy step

// literal escapes s for Caddy's replacer.
func literal(s string) string {
	return strings.NewReplacer(`{`, `\{`, `}`, `\}`).Replace(s)
}

// celString quotes s as a CEL string literal. Braces are written as \u
// escapes so Caddy's placeholder expansion, which runs on the expression text,
// never sees them.
func celString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '\\' || r == '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '{' || r == '}' || r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func celList(vs []string) string {
	q := make([]string, len(vs))
	for i, v := range vs {
		q[i] = celString(v)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

func placeholder(c rules.Cond) string {
	switch c.Field {
	case "path":
		return "{http.request.uri.path}"
	case "host":
		return "{http.request.host}"
	case "method":
		return "{http.request.method}"
	case "query":
		return "{http.request.uri.query." + c.Key + "}"
	case "header":
		return "{http.request.header." + c.Key + "}"
	case "cookie":
		return "{http.request.cookie." + c.Key + "}"
	case "user_agent":
		return "{http.request.header.User-Agent}"
	case "ip":
		return "{http.vars.client_ip}"
	case "country":
		return "{http.vars." + countryVar + "}" // set by the gate's pre handler; "" when unknown
	}
	return `""`
}

// celCond compiles a (validated) condition.
func celCond(c rules.Cond) string {
	var e string
	switch {
	case len(c.All) > 0 || len(c.Any) > 0:
		subs, op := c.All, " && "
		if len(c.Any) > 0 {
			subs, op = c.Any, " || "
		}
		parts := make([]string, len(subs))
		for i, s := range subs {
			parts[i] = celCond(s)
		}
		e = "(" + strings.Join(parts, op) + ")"
	default:
		ph := placeholder(c)
		switch c.Op {
		case "equals":
			e = ph + " == " + celString(c.Value)
		case "prefix":
			e = ph + ".startsWith(" + celString(c.Value) + ")"
		case "suffix":
			e = ph + ".endsWith(" + celString(c.Value) + ")"
		case "contains":
			e = ph + ".contains(" + celString(c.Value) + ")"
		case "regex":
			e = ph + ".matches(" + celString(c.Value) + ")"
		case "glob":
			e = ph + ".matches(" + celString(rules.GlobRE(c.Value)) + ")"
		case "in":
			e = ph + " in " + celList(c.Values)
		case "exists":
			e = ph + ` != ""` // Caddy reads a missing header, parameter or cookie as ""
		case "cidr":
			e = "client_ip(" + strings.Trim(celList(c.Values), "[]") + ")"
		default:
			e = "false"
		}
		e = "(" + e + ")"
	}
	if c.Not {
		return "!" + e
	}
	return e
}

// target turns a location or rewrite path into a Caddy template.
func target(s string) string {
	s = literal(s)
	r := strings.NewReplacer(`\{path\}`, "{http.request.uri.path}", `\{query\}`, "{http.request.uri.query}",
		`\{uri\}`, "{http.request.uri}", `\{host\}`, "{http.request.host}")
	s = r.Replace(s)
	for i := 9; i >= 1; i-- {
		s = strings.ReplaceAll(s, "$"+strconv.Itoa(i), "{http.regexp.kild."+strconv.Itoa(i)+"}")
	}
	return s
}

func headerOps(ops []rules.HeaderOp, where string) obj {
	set, add := obj{}, obj{}
	var del []string
	for _, h := range ops {
		w := h.Where
		if w == "" {
			w = "response"
		}
		if w != where {
			continue
		}
		switch h.Op {
		case "add":
			add[h.Name] = append(asStrings(add[h.Name]), literal(h.Value))
		case "remove":
			del = append(del, h.Name)
		default:
			set[h.Name] = []string{literal(h.Value)}
		}
	}
	out := obj{}
	if len(set) > 0 {
		out["set"] = set
	}
	if len(add) > 0 {
		out["add"] = add
	}
	if len(del) > 0 {
		out["delete"] = del
	}
	if len(out) == 0 {
		return nil
	}
	if where == "response" {
		out["deferred"] = true // applied when the response is written, over the upstream's headers
	}
	return out
}

func asStrings(v any) []string {
	s, _ := v.([]string)
	return s
}

func textResponse(status int, body string, headers obj) obj {
	h := obj{"Content-Type": []string{"text/plain; charset=utf-8"}}
	for k, v := range headers {
		h[k] = v
	}
	return obj{"handler": "static_response", "status_code": status, "headers": h, "body": literal(body)}
}

// ruleRoutes compiles a route's rules into Caddy routes for one subroute.
func ruleRoutes(rs []rules.Rule, rt *ingressv1.HttpRoute) []any {
	var out []any
	for _, r := range rs {
		if r.Disabled {
			continue
		}
		match := obj{}
		if r.When != nil {
			match["expression"] = celCond(*r.When)
		}
		a := r.Then
		if a.Pattern != "" && (a.Type == "redirect" || a.Type == "rewrite") {
			match["path_regexp"] = obj{"name": "kild", "pattern": a.Pattern}
		}
		var handle []any
		switch a.Type {
		case "block":
			handle = append(handle, textResponse(a.StatusOr(), a.Body, nil))
		case "respond":
			h := obj{}
			for _, op := range a.Headers {
				h[op.Name] = []string{literal(op.Value)}
			}
			handle = append(handle, textResponse(a.StatusOr(), a.Body, h))
		case "redirect":
			handle = append(handle, obj{"handler": "static_response", "status_code": a.StatusOr(),
				"headers": obj{"Location": []string{target(a.Location)}}})
		case "rewrite":
			handle = append(handle, obj{"handler": "rewrite", "uri": target(a.Path)})
		case "headers":
			h := obj{"handler": "headers"}
			if req := headerOps(a.Headers, "request"); req != nil {
				h["request"] = req
			}
			if resp := headerOps(a.Headers, "response"); resp != nil {
				h["response"] = resp
			}
			handle = append(handle, h)
		case "cache":
			handle = append(handle, obj{"handler": "headers", "response": obj{"set": obj{"Cache-Control": []string{a.Cache.CacheControl()}}, "deferred": true}})
		case "route":
			handle = append(handle, obj{"handler": "vars", ruleVar: a.Service})
		case "rate_limit", "challenge":
			if rt.GateJson == "" {
				continue // the core gives every route with a gate action a gate config; without one it carries on
			}
			handle = append(handle, gateRule(rt, r))
		default:
			continue
		}
		route := obj{"handle": handle}
		if rules.Terminal(a.Type) {
			// The access log names the rule that decided.
			route["handle"] = append([]any{obj{"handler": "log_append", "key": "kild_rule", "value": r.ID}}, handle...)
			route["terminal"] = true
		}
		if len(match) > 0 {
			route["match"] = []any{match}
		}
		out = append(out, route)
	}
	return out
}

// routeRules parses and validates a route's rules for this router. Bad rules
// are dropped as a whole (the route keeps serving) and reported by Validate.
func routeRules(rt *ingressv1.HttpRoute) ([]rules.Rule, error) {
	rs, err := rules.Parse([]byte(rt.RulesJson))
	if err != nil {
		return nil, err
	}
	if err := rules.Validate(rs, rules.Limits{}, rules.Caps{Fields: ruleFields, Actions: ruleActions}, nil); err != nil {
		return nil, err
	}
	for _, r := range rs {
		if r.Then.Type == "route" && !r.Disabled && rt.RuleTargets[r.Then.Service] == nil {
			return nil, fmt.Errorf("rule %s routes to %s, which has no upstream in this snapshot", r.ID, r.Then.Service)
		}
	}
	return rs, nil
}

// page renders a custom page: the core filled its own placeholders, the
// router's become Caddy's ({{request_id}}: the request's UUID).
func page(html, status string) string {
	return strings.NewReplacer(`\{\{request_id\}\}`, "{http.request.uuid}", `\{\{status\}\}`, status, `\{\{host\}\}`, "{http.request.host}").Replace(literal(html))
}

func htmlResponse(status int, html, statusText string, retryAfter uint32) obj {
	h := obj{"Content-Type": []string{"text/html; charset=utf-8"}, "Cache-Control": []string{"no-store"}}
	if retryAfter > 0 {
		h["Retry-After"] = []string{strconv.Itoa(int(retryAfter))}
	}
	return obj{"handler": "static_response", "status_code": status, "headers": h, "body": page(html, statusText)}
}

// maintenanceHandler answers 503 with the maintenance page unless the client
// is in a bypass range or is a team member (D66): cookie
// kild_maintenance=<secret>, which ?kild_bypass=<secret> sets with a 302 to
// the same URL without the parameter. Built from stock matchers (query,
// protocol, expression, not) and handlers (rewrite's query delete,
// static_response), https://caddyserver.com/docs/json/apps/http/servers/routes/match/,
// so no custom Caddy module is needed. The cookie follows Vercel's protection
// bypass cookie (a redirect with Set-Cookie, SameSite=Lax by default).
func maintenanceHandler(rt *ingressv1.HttpRoute) obj {
	m := rt.GetMaintenance()
	if !m.GetActive() {
		return nil
	}
	html := rt.GetPages().GetMaintenanceHtml() // "": everyone gets the plain answer
	var routes, pass []any                     // pass: matcher sets that reach the app
	if len(m.BypassCidrs) > 0 {
		pass = append(pass, obj{"client_ip": obj{"ranges": m.BypassCidrs}})
	}
	if sec := m.GetBypassSecret(); rules.ValidBypassSecret(sec) { // Validate refuses others; the secret is then safe unescaped
		cookie := rules.BypassCookie + "=" + sec + "; Path=/; HttpOnly; SameSite=Lax"
		if age := m.GetBypassCookieMaxAgeSeconds(); age > 0 {
			cookie += "; Max-Age=" + strconv.Itoa(int(age))
		}
		for _, secure := range []bool{true, false} {
			match, c := obj{"query": obj{rules.BypassQuery: []string{sec}}}, cookie
			if secure {
				match["protocol"], c = "https", cookie+"; Secure"
			}
			routes = append(routes, obj{"match": []any{match}, "handle": []any{
				obj{"handler": "log_append", "key": "kild_rule", "value": "maintenance"},
				obj{"handler": "rewrite", "query": obj{"delete": []string{rules.BypassQuery}}},
				obj{"handler": "static_response", "status_code": 302,
					"headers": obj{"Location": []string{"{http.request.uri}"}, "Set-Cookie": []string{c}, "Cache-Control": []string{"no-store"}}},
			}, "terminal": true})
		}
		pass = append(pass, obj{"expression": "{http.request.cookie." + rules.BypassCookie + "} == " + celString(sec)})
	}
	route := obj{"handle": []any{
		obj{"handler": "log_append", "key": "kild_rule", "value": "maintenance"},
		negotiate(answer{status: 503, html: html, statusText: "503", retry: m.RetryAfterSeconds, json: `{"error":"maintenance","retryAfter":` + strconv.Itoa(int(m.RetryAfterSeconds)) + `}`,
			text: "Kild: this service is down for maintenance. Try again later.\n"}, rt.GetPages().GetAllClients()),
	}, "terminal": true}
	if len(pass) > 0 {
		route["match"] = []any{obj{"not": pass}}
	}
	return obj{"handler": "subroute", "routes": append(routes, route)}
}
