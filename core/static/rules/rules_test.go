package rules

import (
	"net/url"
	"strings"
	"testing"
)

func warned(ws []Warning, line int, sub string) bool {
	for _, w := range ws {
		if w.Line == line && strings.Contains(w.Text, sub) {
			return true
		}
	}
	return false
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
