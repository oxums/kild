package rules

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/*/*.golden.json")

// golden parses every testdata/<dir>/*.txt and compares the result with its .golden.json.
func golden(t *testing.T, dir string, parse func([]byte) any) {
	files, err := filepath.Glob(filepath.Join("testdata", dir, "*.txt"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no testdata in %s: %v", dir, err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.MarshalIndent(parse(src), "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			want := strings.TrimSuffix(f, ".txt") + ".golden.json"
			if *update {
				if err := os.WriteFile(want, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			w, err := os.ReadFile(want)
			if err != nil {
				t.Fatalf("%v (run go test ./core/static/rules/ -update)", err)
			}
			if !bytes.Equal(got, bytes.ReplaceAll(w, []byte("\r\n"), []byte("\n"))) {
				t.Errorf("%s differs from the golden file; run with -update and review the diff. Got:\n%s", f, got)
			}
		})
	}
}

func TestRedirectsGolden(t *testing.T) {
	golden(t, "redirects", func(src []byte) any {
		rs, ws := ParseRedirects(src, 2100)
		return map[string]any{"rules": rs, "warnings": ws, "cycles": Cycles(rs)}
	})
}

func TestHeadersGolden(t *testing.T) {
	golden(t, "headers", func(src []byte) any {
		hs, ws := ParseHeaders(src, 100)
		return map[string]any{"rules": hs, "warnings": ws}
	})
}

func warned(ws []Warning, line int, sub string) bool {
	for _, w := range ws {
		if w.Line == line && strings.Contains(w.Text, sub) {
			return true
		}
	}
	return false
}

func TestRuleParseErrors(t *testing.T) {
	src := "\ufeff# comment\r\n" +
		"/ok /fine 302\r\n" +
		"/only-from\r\n" +
		"/a /b 999\r\n" +
		"/c /d 301 Country=us\r\n" +
		"/e nope\r\n" +
		"/nul\x00 /x\r\n" +
		"/f /g 301 extra\r\n" +
		"/h /i\t\t 307!  \r\n" +
		"/" + strings.Repeat("x", MaxRedirectLine) + " /y\r\n"
	rs, ws := ParseRedirects([]byte(src), 100)
	if len(rs) != 2 || rs[0].From != "/ok" || rs[0].Status != 302 || rs[1].From != "/h" || rs[1].Status != 307 || !rs[1].Force {
		t.Fatalf("rules = %+v", rs)
	}
	for _, c := range []struct {
		line int
		sub  string
	}{
		{3, "no destination"},
		{4, "status 999"},
		{5, "Country=us"},
		{6, "must start with /"},
		{7, "control character"},
		{8, "neither a status"},
		{10, "limit"},
	} {
		if !warned(ws, c.line, c.sub) {
			t.Errorf("no warning on line %d with %q in %+v", c.line, c.sub, ws)
		}
	}
	for _, w := range ws {
		if w.File != "_redirects" || !strings.Contains(w.Text, "Fix:") {
			t.Errorf("warning without file or fix: %+v", w)
		}
		if strings.ContainsRune(w.Text, '\u2014') {
			t.Errorf("em dash in %q", w.Text)
		}
	}

	hs, hws := ParseHeaders([]byte("\ufeff/a\r\n  X-A: 1\r\n  Bad Name: x\r\n  X-B: 2\r\n"), 100)
	if len(hs) != 1 || len(hs[0].Set) != 2 || !warned(hws, 3, "not a valid header name") {
		t.Fatalf("headers = %+v, %+v", hs, hws)
	}
}

func TestRuleLimits(t *testing.T) {
	rs, ws := ParseRedirects([]byte("/a /b\n/c /d\n/e /f\n/g /h\n"), 2)
	if len(rs) != 2 || len(ws) != 1 || !strings.Contains(ws[0].Text, "static.redirects.max") || ws[0].Line != 3 {
		t.Fatalf("rules %+v warnings %+v", rs, ws)
	}
	hs, hws := ParseHeaders([]byte("/a\n  X: 1\n/b\n  X: 2\n/c\n  X: 3\n"), 1)
	if len(hs) != 1 || len(hws) != 1 || !strings.Contains(hws[0].Text, "static.headers.max") {
		t.Fatalf("rules %+v warnings %+v", hs, hws)
	}
}

func TestRewriteInternalOnly(t *testing.T) {
	rs, ws := ParseRedirects([]byte(
		"/api/* https://api.example.com/:splat 200\n"+
			"/gone https://example.com/404 404\n"+
			"/app/* /app/index.html 200\n"+
			"/out/* https://example.com/:splat 302\n"), 0)
	if len(rs) != 2 || rs[0].From != "/app/*" || rs[1].From != "/out/*" {
		t.Fatalf("rules = %+v", rs)
	}
	if !warned(ws, 1, "Proxy: /api/*") || !warned(ws, 1, "Settings") || !warned(ws, 2, "outside URL") {
		t.Fatalf("warnings = %+v", ws)
	}
}

func TestHeaderDenyList(t *testing.T) {
	for _, n := range []string{"Connection", "keep-alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection",
		"TE", "Trailer", "Transfer-Encoding", "Upgrade", "Content-Length", "content-encoding", "Content-Range", "Date",
		"Location", "Set-Cookie", "Server", "Age", "Alt-Svc", "Allow", "Accept-Ranges"} {
		if !Denied(n) {
			t.Errorf("Denied(%q) = false", n)
		}
	}
	for _, n := range []string{"Server-Timing", "Cache-Control", "Content-Type", "X-Frame-Options", "Content-Security-Policy", "Link"} {
		if Denied(n) {
			t.Errorf("Denied(%q) = true", n)
		}
	}
	hs, ws := ParseHeaders([]byte("/*\n  Transfer-Encoding: chunked\n  Server-Timing: miss\n  content-length: 1\n"), 0)
	if len(hs) != 1 || len(hs[0].Set) != 1 || hs[0].Set[0][0] != "Server-Timing" {
		t.Fatalf("rules = %+v", hs)
	}
	if !warned(ws, 2, "Transfer-Encoding cannot be set") || !warned(ws, 4, "content-length cannot be set") {
		t.Fatalf("warnings = %+v", ws)
	}
}

func TestRedirectCycle(t *testing.T) {
	for _, c := range []struct {
		name, src string
		loops     int
		lines     string
	}{
		{"pair", "/a /b 301\n/b /a 301\n", 1, "line 1 sends /a to /b, line 2 sends /b to /a"},
		{"index", "/* /index.html 301\n", 1, "the server shortens /index.html to /"},
		{"splat", "/old/* /new/:splat 301\n", 0, ""},
		{"rewrites", "/a /b 200\n/b /a 200\n", 0, ""},
		{"rewrite breaks chain", "/a /b 301\n/b /c 200\n/c /a 301\n", 0, ""},
		{"chain of three", "/x /a 301\n/a /b 302\n/b /c 307\n/c /a 308\n", 1, "line 4 sends /c to /a"},
		{"slash", "/trailing /trailing/ 301\n/notrailing/ /notrailing 301\n", 0, ""},
		{"html", "/x /x.html 301\n", 1, "the server shortens /x.html to /x"},
		{"growing splat", "/* /new/:splat 301\n", 1, "line 1"},
		{"placeholders", "/a/:x /b/:x 301\n/b/:y /a/:y 301\n", 1, "line 2"},
		{"query", "/a /b?x=1 301\n/b x=1 /a 301\n", 1, "line 2"},
		{"hosts", "http://blog.example.com/* https://www.example.com/blog/:splat 301!\nhttps://www.example.com/blog/* https://blog.example.com/:splat 301\n", 1, "line 2"},
		{"external", "/a https://example.com/a 301\n", 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			rs, ws := ParseRedirects([]byte(c.src), 0)
			if len(ws) != 0 {
				t.Fatalf("parse warnings %+v", ws)
			}
			got := Cycles(rs)
			if len(got) != c.loops {
				t.Fatalf("Cycles = %+v, want %d", got, c.loops)
			}
			if c.loops > 0 && (!strings.Contains(got[0].Text, c.lines) || !strings.Contains(got[0].Text, "Fix:")) {
				t.Fatalf("Cycles text %q lacks %q", got[0].Text, c.lines)
			}
		})
	}
}

const matchRules = `
https://:sub.example.com/go/* https://example.com/:sub/:splat 302
/news/:month/:date/:year/:slug  /blog/:year/:month/:date/:slug
/store id=:id  /blog/:id  301
/store id=:id tag=:tag /posts/:tag/:id 301
/lit page=news /news
/jobs/*  /careers/:splat
/trailing /trailing/ 301
/notrailing/ /notrailing 301
/page/ /page2/#fragment 301
/products/:code/:name /products?code=:code&name=:name
/r/* /:splat 301
/forced /target 200!
/search /find 302
/spa/* /spa/index.html 200
`

func TestMatch(t *testing.T) {
	rs, ws := ParseRedirects([]byte(matchRules), 0)
	if len(ws) != 0 {
		t.Fatalf("warnings %+v", ws)
	}
	forced := func(r *Redirect) bool { return r.Force }
	for _, c := range []struct {
		name, host, path, query string
		keep                    func(*Redirect) bool
		line                    int // 0: no match
		to                      string
	}{
		{"host placeholder", "a.example.com:8443", "/go/x/y", "", nil, 2, "https://example.com/a/x/y"},
		{"host case", "A.Example.COM", "/go/z", "", nil, 2, "https://example.com/a/z"},
		{"host mismatch", "example.org", "/go/x", "", nil, 0, ""},
		{"placeholders", "", "/news/02/12/2004/my-story", "", nil, 3, "/blog/2004/02/12/my-story"},
		{"placeholder needs a segment", "", "/news/02/12/2004", "", nil, 0, ""},
		{"query placeholder", "", "/store", "id=my-blog-post", nil, 4, "/blog/my-blog-post?id=my-blog-post"},
		{"query order", "", "/store", "tag=t&id=1", nil, 5, "/posts/t/1?id=1&tag=t"},
		{"query extra param", "", "/store", "id=1&x=2", nil, 0, ""},
		{"query escaping", "", "/store", "id=a%2Fb", nil, 4, "/blog/a%2Fb?id=a%2Fb"},
		{"query literal", "", "/lit", "page=news", nil, 6, "/news?page=news"},
		{"query literal mismatch", "", "/lit", "page=old", nil, 0, ""},
		{"splat", "", "/jobs/a/b", "", nil, 7, "/careers/a/b"},
		{"splat empty", "", "/jobs/", "", nil, 7, "/careers/"},
		{"splat parent", "", "/jobs", "", nil, 7, "/careers/"},
		{"query pass-through", "", "/jobs/x", "utm=1", nil, 7, "/careers/x?utm=1"},
		{"add slash", "", "/trailing", "", nil, 8, "/trailing/"},
		{"add slash done", "", "/trailing/", "", nil, 0, ""},
		{"remove slash", "", "/notrailing/", "", nil, 9, "/notrailing"},
		{"remove slash done", "", "/notrailing", "", nil, 0, ""},
		{"fragment", "", "/page", "q=1", nil, 10, "/page2/?q=1#fragment"},
		{"own query wins", "", "/products/a b/x", "q=1", nil, 11, "/products?code=a+b&name=x"},
		{"no open redirect", "", "/r//evil.com", "", nil, 12, "/evil.com"},
		{"keep forced", "", "/search", "", forced, 0, ""},
		{"keep forced hit", "", "/forced", "", forced, 13, "/target"},
		{"rewrite", "", "/spa/deep/link", "", nil, 15, "/spa/index.html"},
		{"rewrite to self skipped", "", "/spa/index.html", "", nil, 0, ""},
		{"case sensitive", "", "/SEARCH", "", nil, 0, ""},
		{"empty path", "", "", "", nil, 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			q, _ := url.ParseQuery(c.query)
			r, to, ok := Match(rs, c.host, strings.ReplaceAll(c.path, " ", "%20"), q, c.keep)
			if c.line == 0 {
				if ok {
					t.Fatalf("matched line %d -> %q", r.Line, to)
				}
				return
			}
			if !ok || r.Line != c.line || to != c.to {
				line := 0
				if r != nil {
					line = r.Line
				}
				t.Fatalf("got line %d %q %v, want line %d %q", line, to, ok, c.line, c.to)
			}
		})
	}
}

func TestShadowWarning(t *testing.T) {
	_, ws := ParseRedirects([]byte("/jobs/* /careers/:splat\n/jobs/old /x\n/* /index.html 200\n/late /y\n/later /z 301!\n"), 0)
	if !warned(ws, 2, "line 1 (/jobs/*)") || !warned(ws, 4, "line 3 (/*)") || warned(ws, 5, "never applies") {
		t.Fatalf("warnings %+v", ws)
	}
}

func TestJSONRoundTrip(t *testing.T) {
	rs, _ := ParseRedirects([]byte(matchRules), 0)
	b, err := json.Marshal(rs)
	if err != nil {
		t.Fatal(err)
	}
	var back []Redirect
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"id": {"7"}}
	if _, to, ok := Match(back, "", "/store", q, nil); !ok || to != "/blog/7?id=7" {
		t.Fatalf("uncompiled match = %q %v", to, ok)
	}
	Compile(back)
	if _, to, ok := Match(back, "", "/store", q, nil); !ok || to != "/blog/7?id=7" {
		t.Fatalf("compiled match = %q %v", to, ok)
	}

	hs, _ := ParseHeaders([]byte("/movies/:title\n  X-Movie: :title\n"), 0)
	b, _ = json.Marshal(hs)
	var hback []HeaderRule
	if err := json.Unmarshal(b, &hback); err != nil {
		t.Fatal(err)
	}
	CompileHeaders(hback)
	if got := Headers(hback, "", "/movies/up").Get("X-Movie"); got != "up" {
		t.Fatalf("X-Movie = %q", got)
	}
}

func TestHeaders(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("testdata", "headers", "cloudflare.txt"))
	if err != nil {
		t.Fatal(err)
	}
	hs, _ := ParseHeaders(src, 0)
	for _, c := range []struct {
		name, host, path string
		want             map[string]string
		absent           []string
	}{
		// The request table of https://developers.cloudflare.com/pages/configuration/headers/
		{"secure page", "custom.domain", "/secure/page", map[string]string{"X-Frame-Options": "DENY", "X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer"}, []string{"X-Robots-Tag"}},
		{"static", "custom.domain", "/static/image.jpg", map[string]string{"Access-Control-Allow-Origin": "*", "X-Robots-Tag": "nosnippet"}, nil},
		{"pages.dev home", "myproject.pages.dev", "/home", map[string]string{"X-Robots-Tag": "noindex"}, nil},
		{"pages.dev static joins", "myproject.pages.dev", "/static/styles.css", map[string]string{"X-Robots-Tag": "nosnippet, noindex", "Access-Control-Allow-Origin": "*, https://staging.myproject.pages.dev/"}, nil},
		{"version host", "v2.myproject.pages.dev", "/x", map[string]string{"X-Robots-Tag": "noindex"}, nil},
		{"detach", "", "/photo.jpg", nil, []string{"Content-Security-Policy"}},
		{"detach then set", "", "/assets/model.bin", map[string]string{"Cache-Control": "public, max-age=604800"}, nil},
		{"broad only", "", "/assets/a.css", map[string]string{"Cache-Control": "public, max-age=0, s-maxage=86400"}, nil},
		{"placeholder in value", "", "/movies/up", map[string]string{"X-Movie-Name": `You are watching "up"`}, nil},
		{"app csp joins", "", "/app/x", map[string]string{"Content-Security-Policy": "default-src 'self';, script-src 'self'; frame-ancestors 'none';"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := Headers(hs, c.host, c.path)
			for k, v := range c.want {
				if got := h.Get(k); got != v {
					t.Errorf("%s = %q, want %q (all: %v)", k, got, v, h)
				}
			}
			for _, k := range c.absent {
				if _, ok := h[http.CanonicalHeaderKey(k)]; ok {
					t.Errorf("%s set: %v", k, h)
				}
			}
		})
	}

	// Apply removes a default header and replaces defaults with the first rule's value.
	dst := http.Header{"Content-Security-Policy": {"default"}, "Cache-Control": {"no-cache"}}
	hs2, _ := ParseHeaders([]byte("/*\n  ! Content-Security-Policy\n  Cache-Control: max-age=1\n/x\n  Cache-Control: immutable\n"), 0)
	Apply(hs2, "", "/x", dst)
	if dst.Get("Content-Security-Policy") != "" || dst.Get("Cache-Control") != "max-age=1, immutable" {
		t.Fatalf("Apply = %v", dst)
	}
}

func TestMatchAllocs(t *testing.T) {
	rs, _ := ParseRedirects([]byte(matchRules), 0)
	if n := testing.AllocsPerRun(100, func() { Match(rs, "example.com", "/jobs/a/b", nil, nil) }); n > 2 {
		t.Errorf("Match allocates %.0f times per call", n)
	}
	if n := testing.AllocsPerRun(100, func() { Match(rs, "example.com", "/nothing/", nil, nil) }); n > 1 {
		t.Errorf("a miss allocates %.0f times per call", n)
	}
}

func BenchmarkMatch(b *testing.B) {
	var sb strings.Builder
	for i := range 2000 {
		sb.WriteString("/static/page-" + strings.Repeat("x", i%7) + "/" + string(rune('a'+i%26)) + " /new 301\n")
	}
	sb.WriteString(matchRules)
	rs, _ := ParseRedirects([]byte(sb.String()), 0)
	b.ReportAllocs()
	for b.Loop() {
		Match(rs, "example.com", "/jobs/a/b", nil, nil)
	}
}
