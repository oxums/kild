// Package rules parses and evaluates a static site's _redirects and _headers
// files the way Netlify and Cloudflare Pages do.
//
// Sources:
//   - https://docs.netlify.com/manage/routing/redirects/overview/
//   - https://docs.netlify.com/manage/routing/redirects/redirect-options/
//   - https://docs.netlify.com/manage/routing/redirects/rewrites-proxies/
//   - https://docs.netlify.com/manage/routing/headers/
//   - https://developers.cloudflare.com/pages/configuration/redirects/
//   - https://developers.cloudflare.com/pages/configuration/headers/
//   - github.com/netlify/build packages/redirect-parser (line_parser.js, normalize.js and its fixtures)
//   - github.com/cloudflare/workers-sdk packages/workers-shared (parseRedirects.ts, parseHeaders.ts, rules-engine.ts)
//
// Paths are matched in their escaped form (r.URL.EscapedPath()), as both
// platforms ask rules to be written URL-encoded.
package rules

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
)

// Per-line limits fixed by Cloudflare's docs and parser (workers-shared constants.ts).
const (
	MaxRedirectLine = 1000 // "Each redirect declaration has a 1,000-character limit."
	MaxHeaderLine   = 2000 // "Each line in the _headers file has a 2,000 character limit."
)

// Warning is one problem in a rules file: the file ("_redirects" or "_headers"), its 1-based line (0: none) and what/why/fix.
type Warning struct {
	File string `json:"file"`
	Line int    `json:"line,omitempty"`
	Text string `json:"text"`
}

type parser struct {
	file string
	ws   []Warning
}

func (p *parser) warn(line int, format string, args ...any) {
	p.ws = append(p.ws, Warning{File: p.file, Line: line, Text: fmt.Sprintf(format, args...)})
}

// splitLines drops a UTF-8 BOM and splits on LF; callers trim the CR of CRLF with TrimSpace.
func splitLines(src []byte) []string {
	return strings.Split(strings.TrimPrefix(string(src), "\ufeff"), "\n")
}

// lineOK reports whether a trimmed, non-comment line is within limit and free of control characters.
func (p *parser) lineOK(n int, line string, limit int) bool {
	if len(line) > limit {
		p.warn(n, "Line %d is %d characters long, over the %d-character limit for %s lines, so it is ignored. Fix: shorten it, for example with a * splat or :placeholders.", n, len(line), limit, p.file)
		return false
	}
	for i := 0; i < len(line); i++ {
		if c := line[i]; (c < 0x20 && c != '\t') || c == 0x7f {
			p.warn(n, "Line %d contains the control character 0x%02X at column %d, which no URL or header may hold, so the line is ignored. Fix: delete that character (it often comes from copy and paste).", n, c, i+1)
			return false
		}
	}
	return true
}

// tok is one piece of a compiled pattern: literal text, or a placeholder name.
type tok struct{ lit, ph string }

// pattern is a compiled path or host pattern: tokens before the splat, and after it.
type pattern struct {
	pre, post []tok
	splat     bool
	delim     byte
}

type splatMode int

const (
	noSplat splatMode = iota
	splatEnd
	splatAnywhere
)

// capture is one matched placeholder. decoded: the value came from the query string (already unescaped).
type capture struct {
	name, val string
	decoded   bool
}

func isLetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
func isWord(c byte) bool   { return isLetter(c) || c >= '0' && c <= '9' || c == '_' }

// compilePattern compiles s. delim is '/' for paths and '.' for hosts. names collects
// placeholder names so one name is not used twice across host, path and query.
func compilePattern(s string, delim byte, mode splatMode, names *[]string) (pattern, string) {
	p := pattern{delim: delim}
	cur := &p.pre
	lit := 0
	flush := func(end int) {
		if end > lit {
			*cur = append(*cur, tok{lit: s[lit:end]})
		}
	}
	for i := 0; i < len(s); {
		switch {
		case s[i] == '*':
			switch {
			case mode == noSplat:
				return p, fmt.Sprintf("%q has a * splat in the host, which is not supported. Fix: use one :placeholder per host label, like https://:sub.example.com/.", s)
			case p.splat:
				return p, fmt.Sprintf("%q has more than one * splat; only one is allowed. Fix: keep the last * and use named :placeholders for the other segments.", s)
			case mode == splatEnd && i != len(s)-1:
				return p, fmt.Sprintf("%q has a * that is not at the end; a splat in _redirects can only end the path (like /jobs/*), so /jobs/*.html cannot work. Fix: end the path with * and order more specific rules above it.", s)
			}
			flush(i)
			p.splat = true
			cur = &p.post
			i++
			lit = i
		case s[i] == ':' && i > 0 && s[i-1] == '*' && i+1 < len(s) && isLetter(s[i+1]):
			return p, fmt.Sprintf("%q has a placeholder right after the * splat; a placeholder must start its own segment. Fix: write */:name or use the * alone.", s)
		case s[i] == ':' && (i == 0 || s[i-1] == delim) && i+1 < len(s) && isLetter(s[i+1]):
			j := i + 2
			for j < len(s) && isWord(s[j]) {
				j++
			}
			name := s[i+1 : j]
			if j < len(s) && s[j] != delim {
				return p, fmt.Sprintf("%q has the placeholder :%s followed by %q in the same segment; a placeholder must fill a whole segment. Fix: use :%s alone between %q, or a * splat.", s, name, s[j:j+1], name, string(delim))
			}
			if name == "splat" {
				return p, fmt.Sprintf("%q uses :splat as a placeholder, but :splat is the value of a * splat. Fix: write * in the pattern and :splat only in the target.", s)
			}
			if slices.Contains(*names, name) {
				return p, fmt.Sprintf("%q uses the placeholder :%s twice; each name can be captured once. Fix: rename one of them.", s, name)
			}
			*names = append(*names, name)
			flush(i)
			*cur = append(*cur, tok{ph: name})
			i, lit = j, j
		default:
			i++
		}
	}
	flush(len(s))
	return p, ""
}

func (p *pattern) static() bool {
	if p.splat {
		return false
	}
	for _, t := range p.pre {
		if t.ph != "" {
			return false
		}
	}
	return true
}

func (p *pattern) names(out []string) []string {
	for _, ts := range [2][]tok{p.pre, p.post} {
		for _, t := range ts {
			if t.ph != "" {
				out = append(out, t.ph)
			}
		}
	}
	if p.splat {
		out = append(out, "splat")
	}
	return out
}

// match matches s without regexp or backtracking: placeholders fill whole segments,
// tokens before the splat match from the left, tokens after it from the right,
// and the splat takes what is left (greedy, as Cloudflare's (?<splat>.*)).
func (p *pattern) match(s string, caps []capture) ([]capture, bool) {
	i := 0
	for _, t := range p.pre {
		if t.ph == "" {
			if !strings.HasPrefix(s[i:], t.lit) {
				return caps, false
			}
			i += len(t.lit)
			continue
		}
		j := strings.IndexByte(s[i:], p.delim)
		if j < 0 {
			j = len(s) - i
		}
		if j == 0 {
			return caps, false
		}
		caps = append(caps, capture{name: t.ph, val: s[i : i+j]})
		i += j
	}
	if !p.splat {
		return caps, i == len(s)
	}
	e := len(s)
	for k := len(p.post) - 1; k >= 0; k-- {
		t := p.post[k]
		if t.ph == "" {
			if e-i < len(t.lit) || s[e-len(t.lit):e] != t.lit {
				return caps, false
			}
			e -= len(t.lit)
			continue
		}
		start := i + strings.LastIndexByte(s[i:e], p.delim) + 1
		if start == e {
			return caps, false
		}
		caps = append(caps, capture{name: t.ph, val: s[start:e]})
		e = start
	}
	return append(caps, capture{name: "splat", val: s[i:e]}), true
}

// parseURLPattern splits a rule's source ("/path" or "http(s)://host/path") into host and path.
// note is a non-fatal remark; problem refuses the line.
func parseURLPattern(s string) (host, path, note, problem string) {
	switch {
	case strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://"):
		rest := s[strings.Index(s, "://")+3:]
		host, path = rest, "/"
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			host, path = rest[:i], rest[i:]
		}
		host = strings.ToLower(host)
		if host == "" {
			return "", "", "", fmt.Sprintf("%q has no host after the scheme. Fix: write https://example.com/path, or start with / to match every domain of the site.", s)
		}
		if i := strings.LastIndexByte(host, ':'); i >= 0 && i+1 < len(host) && strings.Trim(host[i+1:], "0123456789") == "" {
			return "", "", "", fmt.Sprintf("%q has a port in the host; rules match on the host name only, whatever the port. Fix: remove %s.", s, host[i:])
		}
		for i := 0; i < len(host); i++ {
			if c := host[i]; !isWord(c) && c != '.' && c != '-' && c != ':' && c != '*' {
				return "", "", "", fmt.Sprintf("%q has %q in the host, which a domain name cannot hold. Fix: remove any user@ part, and write internationalized domains in their xn-- (punycode) form.", s, host[i:i+1])
			}
		}
	case strings.HasPrefix(s, "//"):
		return "", "", "", fmt.Sprintf("%q starts with //, which browsers read as another host. Fix: start with a single / (a path on this site) or write the full https://host/path.", s)
	case strings.HasPrefix(s, "/"):
		path = s
	case schemeOf(s) != "":
		return "", "", "", fmt.Sprintf("%q uses the scheme %s:, but it can only be a path or an http(s) URL. Fix: write /path or https://host/path.", s, schemeOf(s))
	default:
		return "", "", "", fmt.Sprintf("%q does not start with / or https://. Fix: write /%s for a path, or https://%s to match one domain.", s, s, s)
	}
	if i := strings.IndexByte(path, '#'); i >= 0 {
		note = fmt.Sprintf("%q has a #fragment, which browsers never send to the server, so it is ignored for matching. Fix: remove %s from the source.", s, path[i:])
		path = path[:i]
	}
	if msg := unsafePath(path); msg != "" {
		return "", "", "", fmt.Sprintf("%q %s", s, msg)
	}
	return host, encodeNonASCII(path), note, ""
}

// unsafePath refuses backslashes and ".." segments, also when percent-encoded.
func unsafePath(path string) string {
	if strings.IndexByte(path, '\\') >= 0 {
		return "has a backslash, which some servers treat as /. Fix: use / between segments, or %5C for a literal backslash."
	}
	dec, err := url.PathUnescape(path)
	if err != nil {
		return "has a % that does not start a valid %XX escape. Fix: write a literal percent sign as %25."
	}
	for seg := range strings.SplitSeq(strings.ReplaceAll(dec, "\\", "/"), "/") {
		if seg == ".." {
			return "has a .. segment, which could reach outside the site. Fix: write the path without .. segments."
		}
	}
	return ""
}

// schemeOf returns the scheme of a "scheme:..." string, or "".
func schemeOf(s string) string {
	if s == "" || !isLetter(s[0]) {
		return ""
	}
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == ':':
			return strings.ToLower(s[:i])
		case isWord(c) && c != '_', c == '+', c == '.', c == '-':
		default:
			return ""
		}
	}
	return ""
}

// encodeNonASCII percent-encodes raw UTF-8 bytes; browsers send them encoded.
func encodeNonASCII(s string) string {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			n++
		}
	}
	if n == 0 {
		return s
	}
	const hex = "0123456789ABCDEF"
	b := make([]byte, 0, len(s)+2*n)
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 0x80 {
			b = append(b, '%', hex[c>>4], hex[c&15])
		} else {
			b = append(b, c)
		}
	}
	return string(b)
}

// normHost lowercases a request host and drops its port.
func normHost(h string) string {
	if strings.IndexByte(h, ':') >= 0 {
		if hh, _, err := net.SplitHostPort(h); err == nil {
			h = hh
		}
	}
	return strings.ToLower(h)
}

// fill replaces :name and :splat in s with captured values, escaping each for where it lands
// (path, or query and fragment). Unknown names stay as written.
func fill(s string, caps []capture) string {
	if len(caps) == 0 || strings.IndexByte(s, ':') < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 64)
	inQuery := false
	last := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '?' || c == '#' {
			inQuery = true
		}
		if c != ':' || i+1 >= len(s) || !isLetter(s[i+1]) {
			continue
		}
		j := i + 2
		for j < len(s) && isWord(s[j]) {
			j++
		}
		k := slices.IndexFunc(caps, func(c capture) bool { return c.name == s[i+1:j] })
		if k < 0 {
			continue
		}
		b.WriteString(s[last:i])
		b.WriteString(escapeFor(caps[k], inQuery))
		last = j
		i = j - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func escapeFor(c capture, inQuery bool) string {
	switch {
	case !inQuery && !c.decoded:
		return c.val
	case !inQuery:
		return url.PathEscape(c.val)
	case c.decoded:
		return url.QueryEscape(c.val)
	}
	if v, err := url.PathUnescape(c.val); err == nil {
		return url.QueryEscape(v)
	}
	return url.QueryEscape(c.val)
}
