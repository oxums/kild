package router

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The core's own evaluator for the format, so "Try a request" needs no
// running router. It follows what routers must do (n/caddy does it this way):
//   - rules see the request as earlier rules left it (a rewritten path, a set
//     request header);
//   - request header changes and route targets: the later rule wins;
//   - response headers and caching: the earlier rule wins, because each
//     rule's response changes wrap the ones below it and are applied last.
//     This is the one place routers differ from Cloudflare's cache rules
//     (last match wins), and the editor says so.

// Request is a request to try.
type Request struct {
	Method  string            `json:"method,omitempty" doc:"Default GET."`
	URL     string            `json:"url" doc:"A full URL (https://app.example.com/a?b=1) or a path."`
	Headers map[string]string `json:"headers,omitempty" doc:"Request headers, Cookie included."`
	IP      string            `json:"ip,omitempty" doc:"The client address. Default 203.0.113.10."`
	Country string            `json:"country,omitempty" doc:"Two-letter country code, for country conditions."`
	Cleared bool              `json:"cleared,omitempty" doc:"The visitor holds a valid clearance (passed a challenge), so challenge rules let it through."`
}

// Step is what one rule did.
type Step struct {
	RuleID  string   `json:"ruleId"`
	Name    string   `json:"name,omitempty"`
	Matched bool     `json:"matched"`
	Skipped bool     `json:"skipped,omitempty" doc:"Switched off, or after the deciding rule."`
	Why     []string `json:"why,omitempty" doc:"Each test, with whether it held."`
	Effect  string   `json:"effect,omitempty"`
}

// Result is the outcome of a request.
type Result struct {
	Outcome         string            `json:"outcome" enum:"service,block,redirect,respond,rate_limit,challenge"`
	DecidedBy       string            `json:"decidedBy,omitempty" doc:"The terminal rule's id."`
	Status          int               `json:"status,omitempty"`
	Location        string            `json:"location,omitempty"`
	Body            string            `json:"body,omitempty"`
	Path            string            `json:"path" doc:"The path and query the service receives."`
	Service         string            `json:"service,omitempty" doc:"Another service a route rule picked."`
	RequestHeaders  map[string]string `json:"requestHeaders,omitempty" doc:"Headers the service receives, after the rules."`
	ResponseHeaders map[string]string `json:"responseHeaders,omitempty" doc:"Headers the rules put on the response (removed ones are empty)."`
	Steps           []Step            `json:"steps"`
	Gate            string            `json:"gate,omitempty" doc:"What the edge gate did, as the access log says it: rate_limited, delayed, challenged, cleared."`
	DelayMs         int64             `json:"delayMs,omitempty" doc:"How long a rate limit held the request before it carried on."`
}

type req struct {
	method, host, path, query, ip, country string
	h                                      http.Header
}

// Evaluate runs rules against r. Rules must be valid (Validate). Gate
// actions are described, not counted: a rate limit passes, a challenge
// answers unless r.Cleared ("Try a request").
func Evaluate(rules []Rule, r Request) (*Result, error) {
	return EvaluateGate(rules, r, nil)
}

// EvaluateGate is Evaluate with the router's gate running the gate actions
// (core/router/gate); nil describes them as Evaluate does.
func EvaluateGate(rules []Rule, r Request, gate GateFunc) (*Result, error) {
	raw := r.URL
	if raw == "" {
		raw = "/"
	}
	if strings.HasPrefix(raw, "/") {
		raw = "http://example.invalid" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%q is not a URL; type a full URL like https://app.example.com/path or a path like /path", r.URL)
	}
	q := &req{method: strings.ToUpper(r.Method), host: strings.ToLower(u.Hostname()), path: u.EscapedPath(), query: u.RawQuery,
		ip: r.IP, country: strings.ToUpper(r.Country), h: http.Header{}}
	if q.method == "" {
		q.method = "GET"
	}
	if q.path == "" {
		q.path = "/"
	}
	if q.ip == "" {
		q.ip = "203.0.113.10"
	}
	for k, v := range r.Headers {
		q.h.Set(k, v)
	}
	res := &Result{Outcome: "service", Steps: []Step{}}
	var respOps [][]HeaderOp // per matching rule, in order
	for _, rule := range rules {
		st := Step{RuleID: rule.ID, Name: rule.Name}
		if rule.Disabled || res.DecidedBy != "" {
			st.Skipped = true
			res.Steps = append(res.Steps, st)
			continue
		}
		ok := true
		if rule.When != nil {
			ok = evalCond(*rule.When, q, &st.Why)
		}
		var groups []string
		if ok && rule.Then.Pattern != "" {
			m := regexp.MustCompile(rule.Then.Pattern).FindStringSubmatch(q.path)
			ok = m != nil
			st.Why = append(st.Why, mark(ok)+fmt.Sprintf(" path matches pattern %q", rule.Then.Pattern))
			groups = m
		}
		st.Matched = ok
		if ok {
			a := rule.Then
			switch a.Type {
			case "block", "respond":
				res.Outcome, res.DecidedBy, res.Status, res.Body = a.Type, rule.ID, a.StatusOr(), a.Body
				if a.Type == "respond" {
					respOps = append(respOps, a.Headers)
				}
				st.Effect = fmt.Sprintf("answers %d", res.Status)
			case "redirect":
				res.Outcome, res.DecidedBy, res.Status = "redirect", rule.ID, a.StatusOr()
				res.Location = expand(a.Location, q, groups)
				st.Effect = fmt.Sprintf("redirects (%d) to %s", res.Status, res.Location)
			case "rewrite":
				to := expand(a.Path, q, groups)
				if p, qs, has := strings.Cut(to, "?"); has {
					q.path, q.query = p, qs
				} else {
					q.path = to // the query string is kept, as Caddy's rewrite does
				}
				st.Effect = "rewrites the path to " + uri(q)
			case "headers":
				var changed []string
				for _, h := range a.Headers {
					if h.Where == "request" {
						switch h.Op {
						case "add":
							q.h.Add(h.Name, h.Value)
						case "remove":
							q.h.Del(h.Name)
						default:
							q.h.Set(h.Name, h.Value)
						}
					} else {
						respOps = append(respOps, []HeaderOp{h})
					}
					changed = append(changed, firstNonEmpty(h.Op, "set")+" "+firstNonEmpty(h.Where, "response")+" "+h.Name)
				}
				st.Effect = strings.Join(changed, ", ")
			case "cache":
				cc := a.Cache.CacheControl()
				respOps = append(respOps, []HeaderOp{{Where: "response", Op: "set", Name: "Cache-Control", Value: cc}})
				st.Effect = "Cache-Control: " + cc
			case "route":
				res.Service = a.Service
				st.Effect = "sends the request to service " + a.Service
			case "rate_limit", "challenge":
				g := GateRequest{Method: q.method, Host: q.host, Path: q.path, Query: q.query, IP: q.ip, Country: q.country, Header: q.h}
				var ans GateAnswer
				if gate != nil {
					ans = gate(rule, g)
				} else {
					ans = tryGate(rule, g, r.Cleared)
				}
				st.Effect = ans.Effect
				if ans.Tag != "" {
					res.Gate = ans.Tag
				}
				res.DelayMs += ans.Delay.Milliseconds()
				if ans.Status != 0 {
					res.Outcome, res.DecidedBy, res.Status, res.Body, res.Location = a.Type, rule.ID, ans.Status, ans.Body, ans.Location
					if len(ans.Headers) > 0 {
						hs := make([]HeaderOp, 0, len(ans.Headers))
						for k, v := range ans.Headers {
							hs = append(hs, HeaderOp{Where: "response", Op: "set", Name: k, Value: v})
						}
						slices.SortFunc(hs, func(x, y HeaderOp) int { return strings.Compare(x.Name, y.Name) })
						respOps = append(respOps, hs)
					}
				}
			}
		}
		res.Steps = append(res.Steps, st)
	}
	res.Path = uri(q)
	res.RequestHeaders = map[string]string{}
	for k := range q.h {
		res.RequestHeaders[k] = strings.Join(q.h.Values(k), ",")
	}
	// Earlier rules win on the response: apply in reverse order.
	rh := http.Header{}
	removed := map[string]bool{}
	for _, ops := range slices.Backward(respOps) {
		for _, h := range ops {
			if h.Where == "request" {
				continue
			}
			switch h.Op {
			case "add":
				rh.Add(h.Name, h.Value)
				delete(removed, http.CanonicalHeaderKey(h.Name))
			case "remove":
				rh.Del(h.Name)
				removed[http.CanonicalHeaderKey(h.Name)] = true
			default:
				rh.Set(h.Name, h.Value)
				delete(removed, http.CanonicalHeaderKey(h.Name))
			}
		}
	}
	if len(rh) > 0 || len(removed) > 0 {
		res.ResponseHeaders = map[string]string{}
		for k := range rh {
			res.ResponseHeaders[k] = strings.Join(rh.Values(k), ", ")
		}
		for k := range removed {
			res.ResponseHeaders[k] = ""
		}
	}
	return res, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func uri(q *req) string {
	if q.query != "" {
		return q.path + "?" + q.query
	}
	return q.path
}

func mark(ok bool) string {
	if ok {
		return "✓"
	}
	return "✗"
}

// expand fills a location or rewrite path's placeholders.
func expand(s string, q *req, groups []string) string {
	return phRE.ReplaceAllStringFunc(s, func(ph string) string {
		switch ph {
		case "{path}":
			return q.path
		case "{query}":
			return q.query
		case "{uri}":
			return uri(q)
		case "{host}":
			return q.host
		}
		if ph[0] == '$' {
			if i, _ := strconv.Atoi(ph[1:]); i < len(groups) {
				return groups[i]
			}
			return ""
		}
		return ph
	})
}

// Value is the request's value for a field (as routers read it: a header's
// values joined by commas, a query parameter's values joined by commas).
func (q *req) value(c Cond) (string, bool) {
	switch c.Field {
	case "path":
		return q.path, true
	case "host":
		return q.host, true
	case "method":
		return q.method, true
	case "ip":
		return q.ip, true
	case "country":
		return q.country, q.country != ""
	case "user_agent":
		v := q.h.Get("User-Agent")
		return v, v != ""
	case "header":
		v := strings.Join(q.h.Values(c.Key), ",")
		return v, v != ""
	case "query":
		v, _ := url.ParseQuery(q.query)
		s := strings.Join(v[c.Key], ",")
		return s, s != ""
	case "cookie":
		hr := http.Request{Header: q.h}
		for _, ck := range hr.Cookies() {
			if strings.EqualFold(ck.Name, c.Key) {
				return ck.Value, ck.Value != ""
			}
		}
	}
	return "", false
}

func evalCond(c Cond, q *req, why *[]string) bool {
	var ok bool
	switch {
	case len(c.All) > 0:
		ok = true
		for _, s := range c.All {
			ok = evalCond(s, q, why) && ok // evaluate all, so the trace explains each
		}
	case len(c.Any) > 0:
		for _, s := range c.Any {
			ok = evalCond(s, q, why) || ok
		}
	default:
		v, present := q.value(c)
		ok = test(c, v, present)
		name := c.Field
		if c.Key != "" {
			name += " " + c.Key
		}
		desc := fmt.Sprintf("%s %s %q", name, c.Op, c.Value)
		if len(c.Values) > 0 {
			desc = fmt.Sprintf("%s %s [%s]", name, c.Op, strings.Join(c.Values, ", "))
		}
		if c.Op == "exists" {
			desc = name + " exists"
		}
		if c.Not {
			desc = "not " + desc
		}
		*why = append(*why, mark(ok != c.Not)+" "+desc+fmt.Sprintf(" (is %q)", v))
		return ok != c.Not
	}
	return ok != c.Not
}

func test(c Cond, v string, present bool) bool {
	switch c.Op {
	case "exists":
		return present
	case "equals":
		return v == c.Value
	case "prefix":
		return strings.HasPrefix(v, c.Value)
	case "suffix":
		return strings.HasSuffix(v, c.Value)
	case "contains":
		return strings.Contains(v, c.Value)
	case "regex":
		return regexp.MustCompile(c.Value).MatchString(v)
	case "glob":
		return regexp.MustCompile(GlobRE(c.Value)).MatchString(v)
	case "in":
		return slices.Contains(c.Values, v)
	case "cidr":
		ip := net.ParseIP(v)
		for _, s := range c.Values {
			if _, n, err := net.ParseCIDR(s); err == nil && ip != nil && n.Contains(ip) {
				return true
			}
		}
	}
	return false
}
