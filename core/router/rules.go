// Package router holds Kild's router-neutral rule format (D27, D62): ordered
// rules per service that block, redirect, respond, rewrite, change headers,
// override caching or route a request to another service, plus custom error
// and maintenance pages and uploaded certificates. Routers compile the format
// to their own configuration (n/caddy: plugins/ingress/caddy/rules.go); the
// core evaluates it itself for "Try a request", so that needs no router.
//
// Designed after:
//   - Railway edge rules (cards in order, first terminal match wins);
//   - Cloudflare Rules: redirect, transform and cache rules run in phases and,
//     for cache settings, the last matching rule wins
//     (https://developers.cloudflare.com/ruleset-engine/reference/phases-list,
//     https://developers.cloudflare.com/cache/how-to/cache-rules/order);
//   - Vercel and Netlify redirects and headers (status defaults, $1/:splat
//     captures, response headers per path);
//   - Caddy request matchers and the CEL expression matcher
//     (https://caddyserver.com/docs/caddyfile/matchers), which is what n/caddy
//     compiles every condition to.
//
// Regular expressions are RE2 (Go regexp and CEL's matches()), which run in
// linear time, so a rule cannot be a ReDoS.
package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Rule is one ordered rule. Rules run top to bottom; the first matching rule
// with a terminal action decides the outcome, non-terminal ones apply and the
// request carries on.
type Rule struct {
	ID       string `json:"id" doc:"Stable id: lowercase letters, digits and dashes. Access logs name the rule that decided by it."`
	Name     string `json:"name,omitempty" doc:"What the rule is for, shown on its card."`
	Disabled bool   `json:"disabled,omitempty" doc:"Switched off: kept, never matched."`
	When     *Cond  `json:"when,omitempty" doc:"The condition. Absent: every request."`
	Then     Action `json:"then"`
}

// Cond is a condition: a group (All or Any, nested) or one test.
type Cond struct {
	All    []Cond   `json:"all,omitempty" doc:"Every one must hold (And)."`
	Any    []Cond   `json:"any,omitempty" doc:"At least one must hold (Or)."`
	Field  string   `json:"field,omitempty" enum:"path,host,method,query,header,cookie,ip,country,user_agent"`
	Key    string   `json:"key,omitempty" doc:"The query parameter, header or cookie name."`
	Op     string   `json:"op,omitempty" enum:"equals,glob,prefix,suffix,contains,regex,in,cidr,exists"`
	Value  string   `json:"value,omitempty"`
	Values []string `json:"values,omitempty" doc:"For in and cidr."`
	Not    bool     `json:"not,omitempty" doc:"Negate the test or group."`
}

// Action is what a matching rule does.
type Action struct {
	Type     string     `json:"type" enum:"block,redirect,respond,rewrite,headers,cache,route,rate_limit,challenge"`
	Status   int        `json:"status,omitempty" doc:"block (400–599, default 403), redirect (301, 302, 303, 307, 308; default 302), respond (200–599, default 200), rate_limit's reject (400–599, default 429)."`
	Body     string     `json:"body,omitempty" doc:"block and respond: the response body."`
	Location string     `json:"location,omitempty" doc:"redirect: an absolute http(s) URL or a path. Placeholders: {path}, {query}, {uri}, {host}, $1–$9 (from pattern)."`
	Path     string     `json:"path,omitempty" doc:"rewrite: the new path (and optional ?query). Same placeholders as location."`
	Pattern  string     `json:"pattern,omitempty" doc:"redirect and rewrite: a regular expression the path must also match; its groups are $1–$9."`
	Headers  []HeaderOp `json:"headers,omitempty" doc:"headers: changes to the request or the response; respond: response headers."`
	Cache    *Cache     `json:"cache,omitempty" doc:"cache: the caching override."`
	Service  string     `json:"service,omitempty" doc:"route: the id of another service in the same environment."`
	// rate_limit and challenge run in the router's edge gate (core/router/gate, D197).
	Key         string `json:"key,omitempty" doc:"rate_limit: what one bucket counts: ip (the client address, IPv6 grouped by gate.rate.ipv6_prefix; default), token (the Authorization header) or header:<Name>. A request without the header counts against its address."`
	Rate        int    `json:"rate,omitempty" doc:"rate_limit: requests allowed per period."`
	Per         string `json:"per,omitempty" enum:"second,minute,hour,day" doc:"rate_limit: the period (default minute)."`
	Burst       int    `json:"burst,omitempty" doc:"rate_limit: requests allowed at once before the rate applies; default rate."`
	Over        string `json:"over,omitempty" enum:"reject,challenge,delay" doc:"rate_limit: what happens over the limit: reject (429 with Retry-After; default), challenge (a visitor who passes a challenge gets through) or delay (wait up to gate.rate.max_delay, then reject)."`
	Mode        string `json:"mode,omitempty" enum:"auto,checkbox" doc:"challenge: auto (solved in the background; default) or checkbox (the visitor ticks a box)."`
	Clearance   int    `json:"clearance,omitempty" doc:"challenge: seconds a solved challenge lasts; 0: the setting challenge.clearance."`
	BindAddress bool   `json:"bindAddress,omitempty" doc:"challenge: a clearance works only from the address that earned it."`
}

// HeaderOp changes one header.
type HeaderOp struct {
	Where string `json:"where,omitempty" enum:"request,response" doc:"Default response."`
	Op    string `json:"op,omitempty" enum:"set,add,remove" doc:"Default set."`
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
}

// Cache overrides caching. It always works through Cache-Control, which is
// what a CDN in front obeys; routers with the cache capability also cache.
type Cache struct {
	Mode string `json:"mode" enum:"set,cdn,bypass" doc:"set: browsers and CDNs keep it ttl seconds; cdn: only shared caches (s-maxage); bypass: never stored."`
	TTL  int    `json:"ttl,omitempty" doc:"Seconds (set and cdn)."`
}

// The format's vocabulary.
var (
	Fields  = []string{"path", "host", "method", "query", "header", "cookie", "ip", "country", "user_agent"}
	Ops     = []string{"equals", "glob", "prefix", "suffix", "contains", "regex", "in", "cidr", "exists"}
	Actions = []string{"block", "redirect", "respond", "rewrite", "headers", "cache", "route", "rate_limit", "challenge"}
	// GateActions run in the router's edge gate: a router needs Capabilities.gate for them.
	GateActions = []string{"rate_limit", "challenge"}
	Periods     = map[string]int{"second": 1, "minute": 60, "hour": 3600, "day": 86400}
)

// Terminal reports whether an action ends the request at the router.
func Terminal(t string) bool { return t == "block" || t == "redirect" || t == "respond" }

// Limits bound what one service may configure (settings router.rules.*).
type Limits struct {
	MaxRules      int // per service
	MaxConditions int // tests per rule, groups included
	MaxValues     int // per in/cidr list
	MaxBodyBytes  int // block and respond bodies
	MaxPattern    int // regular expression length
}

// Caps is what a router can run: the fields and actions it declares.
// Empty slices mean "everything in the format".
type Caps struct {
	Fields  []string `json:"fields"`
	Actions []string `json:"actions"`
}

// Error is a rule problem: where (a JSON pointer under the rules array), what
// and how to fix it.
type Error struct {
	Path string `json:"path"`
	Msg  string `json:"message"`
}

func (e Error) Error() string { return e.Path + ": " + e.Msg }

// Errors is every problem found.
type Errors []Error

func (es Errors) Error() string {
	parts := make([]string, len(es))
	for i, e := range es {
		parts[i] = e.Error()
	}
	return strings.Join(parts, "; ")
}

var (
	idRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	keyRE    = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]{0,63}$`) // fits Caddy placeholder names
	tokenRE  = regexp.MustCompile(`^[!#$%&'*+.^_` + "`" + `|~0-9A-Za-z-]{1,64}$`)
	methodRE = regexp.MustCompile(`^[A-Z]{1,16}$`)
	phRE     = regexp.MustCompile(`\{[a-z]+\}|\$[1-9]`)
	countrRE = regexp.MustCompile(`^[A-Z]{2}$`)
)

// Placeholders allowed in redirect locations and rewrite paths.
var Placeholders = []string{"{path}", "{query}", "{uri}", "{host}"}

// Headers no rule may set or remove: they frame the message or carry the
// route, so changing them could break the connection or other services.
var protectedHeaders = map[string]bool{
	"connection": true, "content-length": true, "transfer-encoding": true, "te": true, "trailer": true,
	"upgrade": true, "keep-alive": true, "proxy-connection": true, "proxy-authorization": true, "proxy-authenticate": true,
	"host": true,
}

// Parse decodes rules from the stored JSON (null and empty mean none).
func Parse(raw []byte) ([]Rule, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var rs []Rule
	if err := json.Unmarshal(raw, &rs); err != nil {
		return nil, fmt.Errorf("router rules are not valid JSON (%v); fix them in Edit as JSON or reset them", err)
	}
	return rs, nil
}

// Validate checks rules against the limits and the router's caps. It returns
// nil or Errors. services, when not nil, are the ids a route action may name
// (the other services of the environment).
func Validate(rs []Rule, l Limits, caps Caps, services map[string]bool) error {
	var errs Errors
	bad := func(path, format string, a ...any) { errs = append(errs, Error{path, fmt.Sprintf(format, a...)}) }
	if l.MaxRules > 0 && len(rs) > l.MaxRules {
		bad("", "%d rules; a service may have at most %d (setting router.rules.max_per_service). Remove or merge rules, or ask an admin to raise the limit", len(rs), l.MaxRules)
	}
	ids := map[string]bool{}
	for i, r := range rs {
		p := "/" + strconv.Itoa(i)
		switch {
		case !idRE.MatchString(r.ID):
			bad(p+"/id", "id %q must be 1–40 lowercase letters, digits or dashes", r.ID)
		case ids[r.ID]:
			bad(p+"/id", "id %q is used by two rules; give each rule its own id", r.ID)
		}
		ids[r.ID] = true
		if len(r.Name) > 80 || strings.ContainsAny(r.Name, "\r\n") {
			bad(p+"/name", "a name is one line of at most 80 characters")
		}
		n := 0
		if r.When != nil {
			validCond(*r.When, p+"/when", 0, &n, l, caps, bad)
		}
		if l.MaxConditions > 0 && n > l.MaxConditions {
			bad(p+"/when", "%d conditions; a rule may have at most %d (router.rules.max_conditions). Split it into several rules", n, l.MaxConditions)
		}
		validAction(r.Then, p+"/then", l, caps, services, bad)
	}
	if len(errs) == 0 {
		return nil
	}
	return errs
}

// Usable are the saved rules a router can run, and why the others can't. One
// bad rule must not take the others with it, which may protect the route; and
// the limits are for saving: a lower one never switches off what is there.
func Usable(rs []Rule, services map[string]bool) ([]Rule, error) {
	var errs Errors
	if !errors.As(Validate(rs, Limits{}, Caps{}, services), &errs) {
		return rs, nil
	}
	bad := map[string]bool{}
	for _, e := range errs {
		i, _, _ := strings.Cut(strings.TrimPrefix(e.Path, "/"), "/")
		bad[i] = true
	}
	var out []Rule
	for i, r := range rs {
		if !bad[strconv.Itoa(i)] {
			out = append(out, r)
		}
	}
	return out, errs
}

func validCond(c Cond, p string, depth int, n *int, l Limits, caps Caps, bad func(string, string, ...any)) {
	*n++
	if depth > 3 {
		bad(p, "groups nest at most 3 deep; flatten the condition")
		return
	}
	group := len(c.All) > 0 || len(c.Any) > 0
	if group {
		if c.Field != "" || c.Op != "" || len(c.All) > 0 && len(c.Any) > 0 {
			bad(p, "a condition is either a group (all or any) or one test (field, op, value), not both")
			return
		}
		for i, s := range c.All {
			validCond(s, p+"/all/"+strconv.Itoa(i), depth+1, n, l, caps, bad)
		}
		for i, s := range c.Any {
			validCond(s, p+"/any/"+strconv.Itoa(i), depth+1, n, l, caps, bad)
		}
		return
	}
	if !slices.Contains(Fields, c.Field) {
		bad(p+"/field", "unknown field %q; use one of %s", c.Field, strings.Join(Fields, ", "))
		return
	}
	if len(caps.Fields) > 0 && !slices.Contains(caps.Fields, c.Field) {
		bad(p+"/field", "this service's router cannot match on %s (it supports %s); use another field or bind a router that supports it", c.Field, strings.Join(caps.Fields, ", "))
	}
	if !slices.Contains(Ops, c.Op) {
		bad(p+"/op", "unknown operator %q; use one of %s", c.Op, strings.Join(Ops, ", "))
		return
	}
	keyed := c.Field == "query" || c.Field == "header" || c.Field == "cookie"
	if keyed != (c.Key != "") {
		if keyed {
			bad(p+"/key", "%s needs a key: the name of the %s to test", c.Field, c.Field)
		} else {
			bad(p+"/key", "only query, header and cookie take a key")
		}
	} else if keyed && !keyRE.MatchString(c.Key) {
		bad(p+"/key", "key %q may use letters, digits, '_', '-' and '.' (at most 64)", c.Key)
	}
	allowed := map[string][]string{
		"ip":      {"equals", "in", "cidr"},
		"country": {"equals", "in"},
		"method":  {"equals", "in"},
	}[c.Field]
	if allowed == nil {
		allowed = []string{"equals", "glob", "prefix", "suffix", "contains", "regex", "in"}
		if keyed || c.Field == "user_agent" {
			allowed = append(allowed, "exists")
		}
	}
	if !slices.Contains(allowed, c.Op) {
		bad(p+"/op", "%s cannot use %s; it takes %s", c.Field, c.Op, strings.Join(allowed, ", "))
		return
	}
	list := c.Op == "in" || c.Op == "cidr"
	vals := []string{c.Value}
	switch {
	case list && len(c.Values) == 0:
		bad(p+"/values", "%s needs at least one value in values", c.Op)
	case list && l.MaxValues > 0 && len(c.Values) > l.MaxValues:
		bad(p+"/values", "%d values; a list may have at most %d (router.rules.max_values)", len(c.Values), l.MaxValues)
	case list:
		vals = c.Values
	case c.Op == "exists":
		vals = nil
	case c.Value == "":
		bad(p+"/value", "%s needs a value", c.Op)
	}
	for i, v := range vals {
		vp := p + "/value"
		if list {
			vp = p + "/values/" + strconv.Itoa(i)
		}
		if len(v) > 1024 || strings.ContainsAny(v, "\x00\r\n") {
			bad(vp, "a value is one line of at most 1024 characters")
			continue
		}
		switch {
		case c.Op == "regex":
			if l.MaxPattern > 0 && len(v) > l.MaxPattern {
				bad(vp, "the expression is %d characters; at most %d (router.rules.max_pattern)", len(v), l.MaxPattern)
			} else if _, err := regexp.Compile(v); err != nil {
				bad(vp, "not a valid regular expression (RE2 syntax, no lookarounds or backreferences): %v", err)
			}
		case c.Op == "cidr":
			if _, _, err := net.ParseCIDR(v); err != nil {
				bad(vp, "%q is not an address range; write it like 203.0.113.0/24 or 2001:db8::/32", v)
			}
		case c.Field == "ip":
			if net.ParseIP(v) == nil {
				bad(vp, "%q is not an IP address; use cidr for ranges", v)
			}
		case c.Field == "method":
			if !methodRE.MatchString(v) {
				bad(vp, "%q is not an HTTP method; write it in capitals, like GET", v)
			}
		case c.Field == "country":
			if !countrRE.MatchString(v) {
				bad(vp, "%q is not a country code; use two capital letters (ISO 3166-1), like DE", v)
			}
		case c.Field == "host":
			if v != strings.ToLower(v) {
				bad(vp, "hosts compare in lowercase; write %q", strings.ToLower(v))
			}
		}
	}
}

func validAction(a Action, p string, l Limits, caps Caps, services map[string]bool, bad func(string, string, ...any)) {
	if !slices.Contains(Actions, a.Type) {
		bad(p+"/type", "unknown action %q; use one of %s", a.Type, strings.Join(Actions, ", "))
		return
	}
	if len(caps.Actions) > 0 && !slices.Contains(caps.Actions, a.Type) {
		if slices.Contains(GateActions, a.Type) {
			bad(p+"/type", "this service's router has no edge gate, so it cannot run %s (it supports %s); bind the service to n/caddy, n/nginx, n/traefik or n/envoy, or remove the rule", a.Type, strings.Join(caps.Actions, ", "))
		} else {
			bad(p+"/type", "this service's router cannot %s (it supports %s)", a.Type, strings.Join(caps.Actions, ", "))
		}
	}
	body := func() {
		if l.MaxBodyBytes > 0 && len(a.Body) > l.MaxBodyBytes {
			bad(p+"/body", "the body is %d bytes; at most %d (router.rules.max_body_bytes)", len(a.Body), l.MaxBodyBytes)
		}
	}
	pattern := func() {
		if a.Pattern == "" {
			return
		}
		if l.MaxPattern > 0 && len(a.Pattern) > l.MaxPattern {
			bad(p+"/pattern", "the expression is %d characters; at most %d (router.rules.max_pattern)", len(a.Pattern), l.MaxPattern)
		} else if re, err := regexp.Compile(a.Pattern); err != nil {
			bad(p+"/pattern", "not a valid regular expression (RE2 syntax): %v", err)
		} else if re.NumSubexp() > 9 {
			bad(p+"/pattern", "at most 9 groups ($1–$9)")
		}
	}
	target := func(field, v string) {
		for _, ph := range phRE.FindAllString(v, -1) {
			if ph[0] == '{' && !slices.Contains(Placeholders, ph) {
				bad(p+"/"+field, "unknown placeholder %s; use %s or $1–$9", ph, strings.Join(Placeholders, ", "))
			}
			if ph[0] == '$' && a.Pattern == "" {
				bad(p+"/"+field, "%s needs a pattern with groups", ph)
			}
		}
		if strings.ContainsAny(phRE.ReplaceAllString(v, ""), "{}\x00\r\n\\ ") {
			bad(p+"/"+field, "braces, spaces, backslashes and line breaks are not allowed outside placeholders; percent-encode them")
		}
	}
	headers := func(respondOnly bool) {
		for i, h := range a.Headers {
			hp := p + "/headers/" + strconv.Itoa(i)
			where, op := h.Where, h.Op
			if where == "" {
				where = "response"
			}
			if op == "" {
				op = "set"
			}
			switch {
			case where != "request" && where != "response":
				bad(hp+"/where", "where is request or response")
			case respondOnly && (where != "response" || op != "set"):
				bad(hp, "respond sets response headers only")
			case op != "set" && op != "add" && op != "remove":
				bad(hp+"/op", "op is set, add or remove")
			case !tokenRE.MatchString(h.Name):
				bad(hp+"/name", "%q is not a header name", h.Name)
			case protectedHeaders[strings.ToLower(h.Name)]:
				bad(hp+"/name", "%s frames the connection or carries the route, so rules cannot change it", h.Name)
			case op == "remove" && h.Value != "":
				bad(hp+"/value", "remove takes no value")
			case len(h.Value) > 4096 || strings.ContainsAny(h.Value, "\x00\r\n"):
				bad(hp+"/value", "a header value is one line of at most 4096 bytes")
			}
		}
	}
	switch a.Type {
	case "block":
		if a.Status != 0 && (a.Status < 400 || a.Status > 599) {
			bad(p+"/status", "block answers 400–599 (default 403)")
		}
		body()
	case "respond":
		if a.Status != 0 && (a.Status < 200 || a.Status > 599 || a.Status/100 == 3) {
			bad(p+"/status", "respond answers 200–299 or 400–599; use redirect for 3xx")
		}
		body()
		headers(true)
	case "redirect":
		if a.Status != 0 && !slices.Contains([]int{301, 302, 303, 307, 308}, a.Status) {
			bad(p+"/status", "redirect uses 301, 302, 303, 307 or 308 (default 302)")
		}
		pattern()
		switch u, err := url.Parse(phRE.ReplaceAllString(a.Location, "x")); {
		case a.Location == "":
			bad(p+"/location", "redirect needs a location: a path like /new or a URL like https://example.com/")
		case err != nil:
			bad(p+"/location", "not a valid URL: %v", err)
		case u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https", u.Scheme == "" && !strings.HasPrefix(a.Location, "/"),
			u.Scheme == "" && strings.HasPrefix(a.Location, "//"):
			bad(p+"/location", "a location is a path starting with / or an http(s) URL")
		}
		target("location", a.Location)
	case "rewrite":
		pattern()
		switch {
		case !strings.HasPrefix(a.Path, "/") || strings.HasPrefix(a.Path, "//"):
			bad(p+"/path", "a rewrite path starts with a single /")
		case strings.Contains(a.Path, "/../") || strings.HasSuffix(a.Path, "/.."):
			bad(p+"/path", "a rewrite path cannot contain ..")
		}
		target("path", a.Path)
	case "headers":
		if len(a.Headers) == 0 {
			bad(p+"/headers", "add at least one header change")
		}
		headers(false)
	case "cache":
		switch {
		case a.Cache == nil:
			bad(p+"/cache", "cache needs a mode: set, cdn or bypass")
		case a.Cache.Mode != "set" && a.Cache.Mode != "cdn" && a.Cache.Mode != "bypass":
			bad(p+"/cache/mode", "mode is set, cdn or bypass")
		case a.Cache.Mode != "bypass" && (a.Cache.TTL < 1 || a.Cache.TTL > 31_536_000):
			bad(p+"/cache/ttl", "ttl is 1–31536000 seconds (one year)")
		}
	case "rate_limit":
		validRateLimit(a, p, bad)
	case "challenge":
		if a.Mode != "" && a.Mode != "auto" && a.Mode != "checkbox" {
			bad(p+"/mode", "mode is auto or checkbox")
		}
		if a.Clearance < 0 || a.Clearance > 30*86400 {
			bad(p+"/clearance", "clearance is 0 (the setting challenge.clearance) to 2592000 seconds (30 days)")
		}
	case "route":
		switch {
		case a.Service == "":
			bad(p+"/service", "route needs the service to send the request to")
		case services != nil && !services[a.Service]:
			bad(p+"/service", "%q is not another service with a public port in this environment; pick one from the list", a.Service)
		}
	}
}

func validRateLimit(a Action, p string, bad func(string, string, ...any)) {
	switch k := a.Key; {
	case k == "" || k == "ip" || k == "token":
	case strings.HasPrefix(k, "header:"):
		if name := strings.TrimPrefix(k, "header:"); !tokenRE.MatchString(name) {
			bad(p+"/key", "%q is not a header name; write header:X-Api-Key", name)
		}
	default:
		bad(p+"/key", "key is ip, token or header:<Name>")
	}
	if a.Rate < 1 || a.Rate > 1_000_000 {
		bad(p+"/rate", "rate is 1 to 1000000 requests per period")
	}
	if _, ok := Periods[a.Per]; a.Per != "" && !ok {
		bad(p+"/per", "per is second, minute, hour or day")
	}
	if a.Burst < 0 || a.Burst > 1_000_000 {
		bad(p+"/burst", "burst is 0 (the rate) to 1000000")
	}
	switch a.Over {
	case "", "reject", "challenge", "delay":
	default:
		bad(p+"/over", "over is reject, challenge or delay")
	}
	if a.Status != 0 && (a.Status < 400 || a.Status > 599) {
		bad(p+"/status", "a rate limit answers 400–599 (default 429)")
	}
}

// Period is a rate_limit's period in seconds (default a minute).
func (a Action) Period() int {
	if n, ok := Periods[a.Per]; ok {
		return n
	}
	return 60
}

// BurstOr is a rate_limit's burst with its default (the rate) filled in.
func (a Action) BurstOr() int {
	if a.Burst > 0 {
		return a.Burst
	}
	return a.Rate
}

// UsesGate reports whether rules need the router's edge gate: a gate action
// or a country condition (the gate resolves the country).
func UsesGate(rs []Rule) bool {
	var country func(c *Cond) bool
	country = func(c *Cond) bool {
		if c == nil {
			return false
		}
		if c.Field == "country" {
			return true
		}
		for i := range c.All {
			if country(&c.All[i]) {
				return true
			}
		}
		for i := range c.Any {
			if country(&c.Any[i]) {
				return true
			}
		}
		return false
	}
	for _, r := range rs {
		if !r.Disabled && (slices.Contains(GateActions, r.Then.Type) || country(r.When)) {
			return true
		}
	}
	return false
}

// CacheControl is the Cache-Control value a cache action sets.
func (c Cache) CacheControl() string {
	switch c.Mode {
	case "bypass":
		return "no-store"
	case "cdn":
		return "public, max-age=0, s-maxage=" + strconv.Itoa(c.TTL)
	}
	return "public, max-age=" + strconv.Itoa(c.TTL)
}

// GlobRE turns a glob (* any run of characters, ? one character) into an
// anchored RE2 expression.
func GlobRE(g string) string {
	var b strings.Builder
	b.WriteString("^")
	for _, r := range g {
		switch r {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	return b.String()
}

// StatusOr is the action's status code with its default filled in.
func (a Action) StatusOr() int {
	if a.Status != 0 {
		return a.Status
	}
	switch a.Type {
	case "block":
		return 403
	case "redirect":
		return 302
	case "rate_limit":
		return 429
	}
	return 200
}
