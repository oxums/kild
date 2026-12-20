package rules

import (
	"net/http"
	"net/textproto"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// HeaderRule is one _headers block: a path pattern and its header lines.
type HeaderRule struct {
	Line   int         `json:"line"`
	Path   string      `json:"path"` // pattern with :placeholders and * (splat), or a full URL with host (Cloudflare)
	Host   string      `json:"host,omitempty"`
	Set    [][2]string `json:"set,omitempty"`    // name, value, in file order
	Detach []string    `json:"detach,omitempty"` // Cloudflare "! Name": remove a header an earlier matching rule set

	c *hcompiled
}

type hcompiled struct {
	host *pattern
	path pattern
}

// denied maps a lower-case header name a site may not set to why, and what to do instead.
var denied = func() map[string]string {
	m := map[string]string{}
	add := func(why string, names ...string) {
		for _, n := range names {
			m[n] = why
		}
	}
	add("it describes one network connection, not the file, so proxies drop or misread it. Fix: delete the line.",
		"connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "proxy-connection", "te", "trailer", "transfer-encoding", "upgrade")
	add("the server computes it from the bytes it sends, and a wrong value breaks downloads. Fix: delete the line.",
		"content-length", "content-encoding", "content-range", "accept-ranges")
	add("the server and its caches set it on every response (Netlify ignores it too). Fix: delete the line.",
		"date", "age", "server", "allow", "alt-svc")
	add("redirects belong in _redirects. Fix: add a line like /from /to 301 there.", "location")
	add("every visitor and cache would get the same cookie from a static file. Fix: set cookies from a service of the environment.", "set-cookie")
	return m
}()

// Denied reports whether a _headers file may not set the header name (case-insensitive): hop-by-hop headers, framing
// headers the server computes, headers the server owns, Location and Set-Cookie.
func Denied(name string) bool {
	_, ok := denied[strings.ToLower(name)]
	return ok
}

// CompileHeaders prepares rules loaded from JSON for Headers and Apply; see Compile.
func CompileHeaders(hs []HeaderRule) {
	for i := range hs {
		hs[i].c, _ = compileHeader(&hs[i])
	}
}

func compileHeader(h *HeaderRule) (*hcompiled, string) {
	var names []string
	c := &hcompiled{}
	if h.Host != "" {
		hp, msg := compilePattern(h.Host, '.', noSplat, &names)
		if msg != "" {
			return nil, msg
		}
		c.host = &hp
	}
	p, msg := compilePattern(h.Path, '/', splatAnywhere, &names)
	if msg != "" {
		return nil, msg
	}
	c.path = p
	return c, ""
}

func isPathLine(line string) bool {
	if line[0] == '/' {
		return true
	}
	s := schemeOf(line)
	return s != "" && strings.HasPrefix(line[len(s)+1:], "//")
}

// ParseHeaders parses a _headers file the same way; max is "static.headers.max" (counted in path blocks); max <= 0: no limit.
// A path line starts with / or https://; the indented lines under it are "Name: value" or "! Name".
func ParseHeaders(src []byte, max int) ([]HeaderRule, []Warning) {
	p := parser{file: "_headers"}
	var hs []HeaderRule
	var cur *HeaderRule
	skip := false // the current path line was refused: its header lines go with it
	flush := func() {
		if cur == nil {
			return
		}
		if len(cur.Set)+len(cur.Detach) == 0 {
			p.warn(cur.Line, "Line %d (%s) has no header lines under it, so it does nothing. Fix: add indented lines like \"  X-Frame-Options: DENY\" below it, or delete it.", cur.Line, cur.Path)
		} else {
			hs = append(hs, *cur)
		}
		cur = nil
	}
	for i, raw := range splitLines(src) {
		n := i + 1
		line := strings.TrimSpace(raw)
		if line == "" || line[0] == '#' {
			continue
		}
		if isPathLine(line) {
			flush()
			if max > 0 && len(hs) == max {
				p.warn(n, "_headers has more than %d path blocks, so the block at line %d and every block after it are ignored. Why: the setting static.headers.max caps rules to keep every request fast. Fix: merge blocks with * splats and :placeholders, or raise static.headers.max in Settings.", max, n)
				return hs, p.ws
			}
			skip = true
			if !p.lineOK(n, line, MaxHeaderLine) {
				continue
			}
			if f := strings.Fields(line); len(f) > 1 {
				p.warn(n, "Line %d (%q) has text after the path, but a path line holds one URL, with headers on the indented lines below it. Redirect lines (from to status) belong in _redirects. Fix: keep only %s on this line.", n, line, f[0])
				continue
			}
			host, path, note, problem := parseURLPattern(line)
			if problem != "" {
				p.warn(n, "Line %d and its header lines are ignored: the path %s", n, problem)
				continue
			}
			if note != "" {
				p.warn(n, "Line %d: %s", n, note)
			}
			if q := strings.IndexByte(path, '?'); q >= 0 {
				p.warn(n, "Line %d: the path %q has a ?query, but _headers rules match the path only, so it is ignored. Fix: write %s.", n, line, path[:q])
				path = path[:q]
			}
			h := HeaderRule{Line: n, Host: host, Path: path}
			c, msg := compileHeader(&h)
			if msg != "" {
				p.warn(n, "Line %d and its header lines are ignored: %s", n, msg)
				continue
			}
			h.c, cur, skip = c, &h, false
			continue
		}
		if skip {
			continue
		}
		if !p.lineOK(n, line, MaxHeaderLine) {
			continue
		}
		if cur == nil {
			p.warn(n, "Line %d (%q) is a header line with no path above it, so it applies nowhere. Fix: put a path line like /* above it, and indent the header lines.", n, line)
			continue
		}
		p.header(n, line, cur)
	}
	flush()
	return hs, p.ws
}

func (p *parser) header(n int, line string, cur *HeaderRule) {
	if line[0] == '!' {
		if len(line) < 2 || line[1] != ' ' {
			p.warn(n, "Line %d (%q): a detach needs one space after the !, like \"! %s\". Fix: add the space.", n, line, strings.TrimSpace(line[1:]))
			return
		}
		name := strings.TrimSpace(line[2:])
		if !httpguts.ValidHeaderFieldName(name) {
			p.warn(n, "Line %d (%q): %q is not a valid header name (letters, digits and !#$%%&'*+-.^_`|~ only, no spaces or colons). Fix: write \"! Header-Name\".", n, line, name)
			return
		}
		cur.Detach = append(cur.Detach, textproto.CanonicalMIMEHeaderKey(name))
		return
	}
	name, value, ok := strings.Cut(line, ":")
	name, value = strings.TrimSpace(name), strings.TrimSpace(value)
	switch {
	case !ok:
		p.warn(n, "Line %d (%q) is not a header: header lines are \"Name: value\", or \"! Name\" to remove one. Fix: add the colon, or start a new block with a path that begins with /.", n, line)
	case !httpguts.ValidHeaderFieldName(name):
		p.warn(n, "Line %d: %q is not a valid header name (letters, digits and !#$%%&'*+-.^_`|~ only, no spaces). Fix: write it like X-Frame-Options.", n, name)
	case value == "":
		p.warn(n, "Line %d: the header %s has no value, so it is ignored. Fix: add a value after the colon, or use \"! %s\" to remove the header.", n, name, name)
	case !httpguts.ValidHeaderFieldValue(value):
		p.warn(n, "Line %d: the value of %s holds a control character, which would break the response. Fix: delete it.", n, name)
	case Denied(name):
		p.warn(n, "Line %d: %s cannot be set from _headers, so it is ignored: %s", n, name, denied[strings.ToLower(name)])
	default:
		cur.Set = append(cur.Set, [2]string{textproto.CanonicalMIMEHeaderKey(name), value})
	}
}

// Headers returns what the matching _headers rules set for host and path, in file order, merged as Netlify/Cloudflare do
// (repeated names combined with ", " where the docs say so), with Detach applied.
func Headers(hs []HeaderRule, host, path string) http.Header {
	h := http.Header{}
	Apply(hs, host, path, h)
	return h
}

// Apply applies the matching rules to a response's headers, as Cloudflare does: in file order, "! Name" deletes the
// header (a default too, or what an earlier rule set), the first rule that sets a name replaces the default, and
// later rules join their value to it with ", ". :placeholders and :splat in values take the matched text.
func Apply(hs []HeaderRule, host, path string, dst http.Header) {
	if path == "" {
		path = "/"
	}
	host = normHost(host)
	var buf [8]capture
	var touched []string
	for i := range hs {
		r := &hs[i]
		c := r.c
		if c == nil {
			if c, _ = compileHeader(r); c == nil {
				continue
			}
		}
		caps := buf[:0]
		if c.host != nil {
			var ok bool
			if caps, ok = c.host.match(host, caps); !ok {
				continue
			}
		}
		caps, ok := c.path.match(path, caps)
		if !ok {
			continue
		}
		for _, name := range r.Detach {
			dst.Del(name)
		}
		for _, kv := range r.Set {
			v := fill(kv[1], caps)
			if !httpguts.ValidHeaderFieldValue(v) || Denied(kv[0]) {
				continue
			}
			k := textproto.CanonicalMIMEHeaderKey(kv[0])
			if old := dst.Get(k); old != "" && slices.Contains(touched, k) {
				dst[k] = []string{old + ", " + v}
				continue
			}
			dst[k] = []string{v}
			touched = append(touched, k)
		}
	}
}
