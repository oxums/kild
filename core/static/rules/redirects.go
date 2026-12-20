package rules

import (
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// DefaultStatus is the status of a rule that names none (Netlify; Cloudflare uses 302).
const DefaultStatus = 301

// Redirect is one _redirects rule, in file order.
type Redirect struct {
	Line   int               `json:"line"`
	Host   string            `json:"host,omitempty"`  // from a full-URL "from" (Netlify domain-level rule); empty: any host
	From   string            `json:"from"`            // path pattern: literal segments, :placeholder segments, a trailing * (splat)
	Query  map[string]string `json:"query,omitempty"` // Netlify query matching: name -> ":placeholder" or a literal value
	To     string            `json:"to"`              // a path or an absolute http(s) URL; may use :placeholders and :splat
	Status int               `json:"status"`          // default 301
	Force  bool              `json:"force,omitempty"` // trailing "!": applies even when a file exists at the path

	c *compiled
}

type compiled struct {
	host  *pattern
	from  pattern
	query []qmatch
}

type qmatch struct{ key, ph, lit string }

// Statuses lists the status codes a rule may use: 200 rewrites, redirects, and the error pages Netlify serves.
var Statuses = []int{200, 301, 302, 303, 307, 308, 401, 403, 404, 410, 451}

func is3xx(s int) bool { return s >= 300 && s < 400 }

// Compile prepares rules loaded from JSON for Match and Cycles. ParseRedirects
// returns compiled rules; call Compile once after json.Unmarshal, before sharing
// the slice between goroutines. Uncompiled rules still match, only slower.
func Compile(rs []Redirect) {
	for i := range rs {
		rs[i].c, _ = compileRedirect(&rs[i])
	}
}

func compileRedirect(r *Redirect) (*compiled, string) {
	var names []string
	c := &compiled{}
	if r.Host != "" {
		h, msg := compilePattern(r.Host, '.', noSplat, &names)
		if msg != "" {
			return nil, msg
		}
		c.host = &h
	}
	f, msg := compilePattern(r.From, '/', splatEnd, &names)
	if msg != "" {
		return nil, msg
	}
	c.from = f
	keys := make([]string, 0, len(r.Query))
	for k := range r.Query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := r.Query[k]
		if name, ok := placeholder(v); ok {
			if slices.Contains(names, name) {
				return nil, fmt.Sprintf("the query parameter %s=%s reuses the placeholder :%s. Fix: give it its own name.", k, v, name)
			}
			names = append(names, name)
			c.query = append(c.query, qmatch{key: k, ph: name})
		} else {
			c.query = append(c.query, qmatch{key: k, lit: v})
		}
	}
	return c, ""
}

func placeholder(v string) (string, bool) {
	if len(v) < 2 || v[0] != ':' || !isLetter(v[1]) {
		return "", false
	}
	for i := 2; i < len(v); i++ {
		if !isWord(v[i]) {
			return "", false
		}
	}
	return v[1:], true
}

func (c *compiled) names() []string {
	var out []string
	if c.host != nil {
		out = c.host.names(out)
	}
	out = c.from.names(out)
	for _, q := range c.query {
		if q.ph != "" {
			out = append(out, q.ph)
		}
	}
	return out
}

// ParseRedirects parses a _redirects file. Bad lines become warnings with their line number and are skipped; the rest apply.
// max: the most rules kept (later ones are dropped with one warning naming the limit setting "static.redirects.max"); max <= 0: no limit.
func ParseRedirects(src []byte, max int) ([]Redirect, []Warning) {
	p := parser{file: "_redirects"}
	var rs []Redirect
	statics := map[string][]int{} // host + path without trailing slash -> earlier static rules
	var dynamic []int             // earlier rules with placeholders or a splat
	for i, raw := range splitLines(src) {
		n := i + 1
		line := strings.TrimSpace(raw)
		if line == "" || line[0] == '#' {
			continue
		}
		if max > 0 && len(rs) == max {
			p.warn(n, "_redirects has more than %d rules, so line %d and every rule after it are ignored. Why: the setting static.redirects.max caps rules to keep every request fast. Fix: merge rules with * splats and :placeholders, or raise static.redirects.max in Settings.", max, n)
			break
		}
		if !p.lineOK(n, line, MaxRedirectLine) {
			continue
		}
		r, ok := p.redirect(n, line)
		if !ok {
			continue
		}
		if len(r.Query) == 0 {
			key := r.Host + " " + strings.TrimSuffix(r.From, "/")
			if r.c.from.static() && (r.c.host == nil || r.c.host.static()) {
				p.shadowed(rs, &r, statics[key])
				p.shadowed(rs, &r, dynamic)
				statics[key] = append(statics[key], len(rs))
			} else {
				dynamic = append(dynamic, len(rs))
			}
		}
		rs = append(rs, r)
	}
	return rs, p.ws
}

// shadowed warns when an earlier rule answers every request a static rule would see (Netlify's "never triggers").
func (p *parser) shadowed(rs []Redirect, r *Redirect, earlier []int) {
	twin := r.From + "/"
	if r.From != "/" && strings.HasSuffix(r.From, "/") {
		twin = r.From[:len(r.From)-1]
	}
	for _, i := range earlier {
		e := &rs[i]
		if e.Host != "" && r.Host == "" || !e.Force && r.Force {
			continue
		}
		var buf [8]capture
		q1 := request{host: r.Host, path: r.From}
		q2 := request{host: r.Host, path: twin}
		if _, ok := try(e, e.c, &q1, buf[:0]); !ok {
			continue
		}
		if _, ok := try(e, e.c, &q2, buf[:0]); !ok {
			continue
		}
		p.warn(r.Line, "Line %d (%s) never applies: line %d (%s) matches the same requests and comes first, and only the first matching rule applies. Fix: move line %d above line %d, or delete it.", r.Line, r.From, e.Line, e.From, r.Line, e.Line)
		return
	}
}

func statusTok(s string) (int, bool, bool) {
	t := strings.TrimSuffix(s, "!")
	if len(t) != 3 {
		return 0, false, false
	}
	n, err := strconv.Atoi(t)
	if err != nil || n < 100 {
		return 0, false, false
	}
	return n, len(t) < len(s), true
}

// redirect parses one line: from [query...] [to] [status[!]] [conditions...] (netlify-redirect-parser's grammar).
func (p *parser) redirect(n int, line string) (Redirect, bool) {
	toks := strings.Fields(line)
	if i := slices.IndexFunc(toks, func(t string) bool { return t[0] == '#' }); i >= 0 {
		toks = toks[:i] // inline comment; "/a#b" stays a fragment
	}
	r := Redirect{Line: n, Status: DefaultStatus}
	from := toks[0]
	if len(from) > 1 && from[0] != '/' && from[len(from)-1] == ':' {
		p.warn(n, "Line %d (%q) looks like a header, not a redirect, so it is ignored. Headers belong in the _headers file, indented under a path line. Fix: move it to _headers.", n, line)
		return r, false
	}
	if len(toks) == 1 {
		p.warn(n, "Line %d (%q) has a source but no destination, so it is ignored. Each line is: from to [status], like /old /new 301. Fix: add where %s should go.", n, line, from)
		return r, false
	}
	host, path, note, problem := parseURLPattern(from)
	if problem != "" {
		p.warn(n, "Line %d is ignored: its source %s", n, problem)
		return r, false
	}
	if note != "" {
		p.warn(n, "Line %d: %s", n, note)
	}
	if i := strings.IndexByte(path, '?'); i >= 0 {
		p.warn(n, "Line %d is ignored: its source %q has a ?query, which never matches because sources match the path. Fix: list query parameters after the path, separated by spaces, like %s %s.", n, from, path[:i], strings.ReplaceAll(path[i+1:], "&", " "))
		return r, false
	}
	r.Host, r.From = host, path

	rest := toks[1:]
	if status, force, ok := statusTok(rest[0]); ok { // forward rule: "/admin/* 200" means "/admin/* /admin/:splat 200"
		if !strings.HasSuffix(path, "/*") || status/100 != 2 {
			p.warn(n, "Line %d (%q) has no destination. Only a 200 rule whose source ends in /* may leave it out (it then keeps the path). Fix: add the destination before the status, like %s /new %s.", n, line, from, rest[0])
			return r, false
		}
		r.To = path[:len(path)-1] + ":splat"
		r.Status, r.Force = status, force
		rest = rest[1:]
	} else {
		k := slices.IndexFunc(rest, func(t string) bool { return t[0] == '/' || schemeOf(t) != "" })
		if k < 0 {
			bad := slices.IndexFunc(rest, func(t string) bool { return !strings.Contains(t, "=") })
			if bad < 0 {
				p.warn(n, "Line %d is ignored: it has query parameters but no destination. Fix: add the destination after them, like %s /new.", n, line)
			} else {
				p.warn(n, "Line %d is ignored: the destination %q must start with /, http:// or https://. Fix: write /%s for a page of this site, or a full https:// URL for another site.", n, rest[bad], rest[bad])
			}
			return r, false
		}
		for _, q := range rest[:k] {
			key, val, ok := strings.Cut(q, "=")
			if !ok || key == "" {
				p.warn(n, "Line %d is ignored: %q sits between the source and the destination, where only query parameters (name=value or name=:placeholder) may go. Fix: remove it or write it as name=value.", n, q)
				return r, false
			}
			if _, dup := r.Query[key]; dup {
				p.warn(n, "Line %d is ignored: the query parameter %s is listed twice. Fix: keep one.", n, key)
				return r, false
			}
			if r.Query == nil {
				r.Query = map[string]string{}
			}
			r.Query[key] = val
		}
		r.To = rest[k]
		rest = rest[k+1:]
		if len(rest) > 0 {
			if status, force, ok := statusTok(rest[0]); ok {
				r.Status, r.Force = status, force
				rest = rest[1:]
			}
		}
	}
	if len(rest) > 0 {
		if k, _, ok := strings.Cut(rest[0], "="); ok {
			p.warn(n, "Line %d is ignored: it has the condition %s, and Kild does not support Netlify conditions (Country, Language, Role, Cookie, Sign). Applying it without the condition could expose pages to everyone. Fix: remove %s to apply the rule to every visitor, or delete the line.", n, rest[0], k)
		} else {
			p.warn(n, "Line %d is ignored: %q after the destination is neither a status code nor a condition. Fix: write from to [status], like %s %s 301.", n, rest[0], from, r.To)
		}
		return r, false
	}
	if !slices.Contains(Statuses, r.Status) {
		p.warn(n, "Line %d is ignored: status %d is not supported. Use 200 (rewrite), 301, 302, 303, 307 or 308 (redirect), or 401, 403, 404, 410 or 451 (serve the destination with that error status). Fix: change %d to one of those.", n, r.Status, r.Status)
		return r, false
	}
	if msg := checkTarget(&r); msg != "" {
		p.warn(n, "Line %d is ignored: %s", n, msg)
		return r, false
	}
	c, msg := compileRedirect(&r)
	if msg != "" {
		p.warn(n, "Line %d is ignored: %s", n, msg)
		return r, false
	}
	r.c = c
	names := c.names()
	for i := 0; i < len(r.To); i++ {
		if r.To[i] != ':' || i+1 >= len(r.To) || !isLetter(r.To[i+1]) {
			continue
		}
		j := i + 2
		for j < len(r.To) && isWord(r.To[j]) {
			j++
		}
		if name := r.To[i+1 : j]; !slices.Contains(names, name) {
			what := "captures no :" + name
			if name == "splat" {
				what = "has no * splat"
			}
			p.warn(n, "Line %d: the destination uses :%s, but the source %s, so it is sent as the literal text \":%s\". Fix: capture it in the source or remove it from the destination.", n, name, what, name)
		}
		i = j - 1
	}
	return r, true
}

// checkTarget validates and normalizes r.To.
func checkTarget(r *Redirect) string {
	to := r.To
	if strings.HasPrefix(to, "//") {
		return fmt.Sprintf("the destination %q starts with //, which browsers read as another host. Fix: write https://%s for another site, or a single / for this one.", to, strings.TrimLeft(to, "/"))
	}
	if s := schemeOf(to); s != "" {
		if s != "http" && s != "https" {
			return fmt.Sprintf("the destination %q uses the %s: scheme; only http and https destinations are allowed, because other schemes can run code or read files in the visitor's browser. Fix: point it at an https:// page.", to, s)
		}
		rest, ok := strings.CutPrefix(to[len(s)+1:], "//")
		if host, _, _ := strings.Cut(rest, "/"); !ok || host == "" || strings.ContainsAny(host, "\\?#") {
			return fmt.Sprintf("the destination %q is not a valid URL. Fix: write it as %s://host/path.", to, s)
		}
		if !is3xx(r.Status) {
			if r.Status == 200 {
				return fmt.Sprintf("it rewrites %s to the outside URL %s with status 200, which would proxy another site under this domain. Kild serves 200 rewrites only from this site and services of its environment. Fix: to reach a service of the environment, add a proxy rule in the site's Settings (Proxy: %s to the service); to send visitors to the other site, use 301 or 302 instead of 200.", r.From, to, r.From)
			}
			return fmt.Sprintf("it serves the outside URL %s with status %d, which would proxy another site under this domain. Fix: point it at a page of this site, like /404.html.", to, r.Status)
		}
		r.To = encodeNonASCII(to)
		return ""
	}
	if to[0] != '/' {
		return fmt.Sprintf("the destination %q must start with /, http:// or https://. Fix: write /%s.", to, to)
	}
	pathPart, _, _ := strings.Cut(to, "?")
	pathPart, _, _ = strings.Cut(pathPart, "#")
	if msg := unsafePath(pathPart); msg != "" {
		return fmt.Sprintf("the destination %q %s", to, msg)
	}
	r.To = encodeNonASCII(to)
	return ""
}

// request is one lookup; twin is the path with its trailing slash toggled, made on first use.
type request struct {
	host, path, twin string
	query            url.Values
}

func (q *request) twinPath() string {
	if q.twin == "" {
		switch {
		case q.path == "/":
			q.twin = q.path
		case strings.HasSuffix(q.path, "/"):
			q.twin = q.path[:len(q.path)-1]
		default:
			q.twin = q.path + "/"
		}
	}
	return q.twin
}

// Match finds the first rule, in file order, that keep accepts and that matches host, path and query, and returns it with
// its target filled in (placeholders, :splat, and Netlify's query string rules: the incoming query string is passed through
// for 200 rewrites and redirects unless the target sets its own, as the docs say).
//
// path is the escaped request path. As on Netlify, /a and /a/ match the same rules; a rule whose filled target is the
// request itself is skipped ("rules where from and to resolve to the same location are ignored"), which also lets
// Cloudflare-style rules add or remove a trailing slash. keep may be nil.
func Match(rs []Redirect, host, path string, query url.Values, keep func(*Redirect) bool) (r *Redirect, to string, ok bool) {
	i, to := match(rs, host, path, query, keep)
	if i < 0 {
		return nil, "", false
	}
	return &rs[i], to, true
}

func match(rs []Redirect, host, path string, query url.Values, keep func(*Redirect) bool) (int, string) {
	if path == "" {
		path = "/"
	}
	q := request{host: normHost(host), path: path, query: query}
	var buf [8]capture
	for i := range rs {
		r := &rs[i]
		if keep != nil && !keep(r) {
			continue
		}
		c := r.c
		if c == nil {
			if c, _ = compileRedirect(r); c == nil {
				continue
			}
		}
		if to, ok := try(r, c, &q, buf[:0]); ok {
			return i, to
		}
	}
	return -1, ""
}

func try(r *Redirect, c *compiled, q *request, caps []capture) (string, bool) {
	if c.host != nil {
		var ok bool
		if caps, ok = c.host.match(q.host, caps); !ok {
			return "", false
		}
	}
	n := len(caps)
	caps, ok := c.from.match(q.path, caps)
	if !ok {
		if caps, ok = c.from.match(q.twinPath(), caps[:n]); !ok {
			return "", false
		}
	}
	if len(c.query) > 0 {
		if len(q.query) != len(c.query) { // Netlify: "matches only URLs that have only the id parameter and no others"
			return "", false
		}
		for _, m := range c.query {
			vs, ok := q.query[m.key]
			if !ok || len(vs) == 0 {
				return "", false
			}
			if m.ph != "" {
				caps = append(caps, capture{name: m.ph, val: vs[0], decoded: true})
			} else if vs[0] != m.lit {
				return "", false
			}
		}
	}
	to := fill(r.To, caps)
	if schemeOf(to) == "" {
		to = collapseSlashes(to)
		pathPart, _, _ := strings.Cut(to, "?")
		pathPart, _, _ = strings.Cut(pathPart, "#")
		if unsafePath(pathPart) != "" {
			return "", false
		}
	} else if u, err := url.Parse(to); err != nil || u.Host == "" {
		return "", false
	}
	if (r.Status == 200 || is3xx(r.Status)) && len(q.query) > 0 && !strings.Contains(to, "?") {
		base, frag, hasFrag := strings.Cut(to, "#")
		to = base + "?" + q.query.Encode()
		if hasFrag {
			to += "#" + frag
		}
	}
	if schemeOf(to) == "" && self(to, q) {
		return "", false
	}
	return to, true
}

// collapseSlashes turns runs of / in a relative target's path into one, so a captured
// "/evil.com" cannot make "//evil.com" (Cloudflare's normalizeRedirectTarget does the same).
func collapseSlashes(to string) string {
	end := strings.IndexAny(to, "?#")
	if end < 0 {
		end = len(to)
	}
	if !strings.Contains(to[:end], "//") {
		return to
	}
	b := make([]byte, 0, len(to))
	for i := 0; i < end; i++ {
		if to[i] == '/' && len(b) > 0 && b[len(b)-1] == '/' {
			continue
		}
		b = append(b, to[i])
	}
	return string(b) + to[end:]
}

// self reports whether a relative target is the request itself.
func self(to string, q *request) bool {
	base, _, _ := strings.Cut(to, "#")
	p, rawQuery, _ := strings.Cut(base, "?")
	if p != q.path {
		return false
	}
	tq, err := url.ParseQuery(rawQuery)
	if err != nil || len(tq) != len(q.query) {
		return false
	}
	for k, vs := range tq {
		if !slices.Equal(vs, q.query[k]) {
			return false
		}
	}
	return true
}

// Cycles reports redirect loops among 3xx rules (a rule whose target is matched by itself or by a chain of rules that
// leads back), one warning per loop naming the lines. 200 rewrites end a chain. Like Netlify's Pretty URLs and
// Cloudflare's HTML handling, it assumes the server shortens /x/index.html and /x/index to /x/ and /x.html to /x when no
// rule matches, so "/* /index.html 301" is a loop. Placeholders and splats are probed with sample values.
func Cycles(rs []Redirect) []Warning {
	p := parser{file: "_redirects"}
	ours := map[string]bool{}
	for i := range rs {
		if rs[i].c == nil {
			rs[i].c, _ = compileRedirect(&rs[i])
		}
		if rs[i].Host != "" {
			ours[rs[i].Host] = true
		}
	}
	reported := map[string]bool{}
	done := make([]bool, len(rs)) // walked from already; keeps long chains linear instead of cubic
	for start := range rs {
		r := &rs[start]
		if !is3xx(r.Status) || r.c == nil || done[start] {
			continue
		}
		var caps []capture
		for _, name := range r.c.names() {
			caps = append(caps, capture{name: name, val: name})
		}
		host := fill(r.Host, caps)
		cur := fill(r.To, caps)
		if schemeOf(cur) == "" {
			cur = collapseSlashes(cur)
		}
		type hop struct {
			rule      int
			from, to  string
			shortened string
		}
		chain := []hop{{rule: start, from: r.From, to: cur}}
		seen := map[int]int{start: 0}
		for range len(rs) + 1 {
			h, path, query, ok := probe(cur, host, ours)
			if !ok {
				break
			}
			short := ""
			i, next := match(rs, h, path, query, nil)
			if i < 0 || !is3xx(rs[i].Status) {
				c := canonical(path)
				if c == path {
					break
				}
				if i, next = match(rs, h, c, query, nil); i < 0 || !is3xx(rs[i].Status) {
					break
				}
				short, path = path, c
			}
			if k, dup := seen[i]; !dup && done[i] {
				break
			} else if dup {
				loop := chain[k:]
				lines := make([]int, 0, len(loop))
				for _, x := range loop {
					lines = append(lines, rs[x.rule].Line)
				}
				key := fmt.Sprint(slices.Sorted(slices.Values(lines)))
				if !reported[key] {
					reported[key] = true
					var steps []string
					for x, hp := range loop {
						if x > 0 && hp.shortened != "" {
							steps = append(steps, fmt.Sprintf("the server shortens %s to %s", hp.shortened, hp.from))
						}
						steps = append(steps, fmt.Sprintf("line %d sends %s to %s", rs[hp.rule].Line, hp.from, hp.to))
					}
					if short != "" {
						steps = append(steps, fmt.Sprintf("the server shortens %s to %s", short, path))
					}
					steps = append(steps, fmt.Sprintf("and line %d applies again", rs[loop[0].rule].Line))
					p.warn(rs[loop[0].rule].Line, "Redirect loop: %s. Browsers give up with \"too many redirects\". Fix: change one destination so the chain ends on a page no rule matches, or make one of these rules a 200 rewrite.", strings.Join(steps, ", "))
				}
				break
			}
			seen[i] = len(chain)
			chain = append(chain, hop{rule: i, from: path, to: next, shortened: short})
			cur, host = next, h
		}
		for _, x := range chain {
			done[x.rule] = true
		}
	}
	return p.ws
}

// probe turns a filled target into the next request: an absolute URL stays on the site only when a rule names its host.
func probe(to, host string, ours map[string]bool) (string, string, url.Values, bool) {
	if schemeOf(to) != "" {
		u, err := url.Parse(to)
		if err != nil || !ours[strings.ToLower(u.Hostname())] {
			return "", "", nil, false
		}
		host, to = strings.ToLower(u.Hostname()), u.EscapedPath()
		if u.RawQuery != "" {
			to += "?" + u.RawQuery
		}
	}
	base, _, _ := strings.Cut(to, "#")
	path, rawQuery, _ := strings.Cut(base, "?")
	q, _ := url.ParseQuery(rawQuery)
	if path == "" {
		path = "/"
	}
	return host, path, q, true
}

// canonical is the path a Pretty-URLs server redirects to: /x/index.html and /x/index to /x/, /x.html to /x.
func canonical(p string) string {
	for _, s := range []string{"/index.html", "/index"} {
		if strings.HasSuffix(p, s) {
			return p[:len(p)-len(s)+1]
		}
	}
	return strings.TrimSuffix(p, ".html")
}
