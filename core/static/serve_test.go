package static

import (
	"bytes"
	"compress/gzip"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func discardLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

// request is a request for site ("env/res"; empty: a control request) with header pairs.
func request(method, site, target string, kv ...string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	if site != "" {
		r.Header.Set(SiteHeader, site)
	}
	for i := 0; i+1 < len(kv); i += 2 {
		r.Header.Set(kv[i], kv[i+1])
	}
	return r
}

func serve(sv *Server, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	sv.ServeHTTP(w, r)
	return w
}

func do(sv *Server, method, site, target string, kv ...string) *httptest.ResponseRecorder {
	return serve(sv, request(method, site, target, kv...))
}

// site deploys files with the given settings to env1/web and returns a server.
func site(t *testing.T, files map[string]string, s Site, o FileSetOptions) (*Server, *Store) {
	t.Helper()
	st := newStore(t)
	fsH, mH := build(t, st, files, s, o)
	goLive(t, st, "env1", "web", "d1", fsH, mH)
	return NewServer(st, 8, discardLog()), st
}

func TestAtomicSwap(t *testing.T) {
	st := newStore(t)
	const big = 256 << 10
	bodies := map[string][2]string{
		"/index.html": {"<h1>version one</h1>", "<h1>version two</h1>"},
		"/big.txt":    {strings.Repeat("a", big), strings.Repeat("b", big)},
	}
	v1, v2 := map[string]string{}, map[string]string{}
	for p, b := range bodies {
		v1[p], v2[p] = b[0], b[1]
	}
	_, m1 := build(t, st, v1, Site{}, FileSetOptions{})
	_, m2 := build(t, st, v2, Site{}, FileSetOptions{})
	if err := st.SetLive("env1", "web", Pointer{Manifest: m1}); err != nil {
		t.Fatal(err)
	}
	sv := NewServer(st, 4, discardLog())

	stop := make(chan struct{})
	var swaps, swapErrs atomic.Int64
	var swapper sync.WaitGroup
	swapper.Add(1)
	go func() {
		defer swapper.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			m := m1
			if i%2 == 1 {
				m = m2
			}
			if err := st.SetLive("env1", "web", Pointer{Manifest: m}); err != nil {
				swapErrs.Add(1) // Windows refuses to replace a file a reader has open; the next swap goes through
				continue
			}
			swaps.Add(1)
		}
	}()

	var readers sync.WaitGroup
	var bad, unread atomic.Int64
	for g := range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for i := range 150 {
				p := "/index.html"
				if (g+i)%2 == 0 {
					p = "/big.txt"
				}
				w := do(sv, "GET", "env1/web", p)
				body := w.Body.String()
				if runtime.GOOS == "windows" && w.Code == http.StatusNotFound && strings.Contains(body, "Nothing deployed yet") {
					unread.Add(1) // see the skip below
					continue
				}
				if w.Code != http.StatusOK || (body != bodies[p][0] && body != bodies[p][1]) {
					if bad.Add(1) <= 5 {
						t.Errorf("%s: %d, %d bytes starting %q", p, w.Code, len(body), body[:min(len(body), 40)])
					}
				}
			}
		}()
	}
	readers.Wait()
	close(stop)
	swapper.Wait()
	if swaps.Load() < 2 {
		t.Fatalf("only %d swaps (%d refused): the test did not exercise the swap", swaps.Load(), swapErrs.Load())
	}
	t.Logf("%d swaps, %d refused while read", swaps.Load(), swapErrs.Load())
	if unread.Load() > 0 {
		t.Errorf("%d requests could not read the live pointer while it was swapped", unread.Load())
	}
}

func TestCleanURLs(t *testing.T) {
	files := map[string]string{
		"/index.html": "home", "/about.html": "about", "/docs/index.html": "docs", "/docs/intro.html": "intro",
		"/blog.html": "blog", "/blog/index.html": "blog index",
	}
	type want struct {
		status int
		to     string // Location, or the body for 200
	}
	cases := map[bool]map[string]want{
		true: {
			"/":                 {200, "home"},
			"/index.html":       {301, "/"},
			"/about":            {200, "about"},
			"/about.html":       {301, "/about"},
			"/about/":           {301, "/about"},
			"/about.html?x=1":   {301, "/about?x=1"},
			"/docs":             {301, "/docs/"},
			"/docs/":            {200, "docs"},
			"/docs/index.html":  {301, "/docs/"},
			"/docs/intro":       {200, "intro"},
			"/docs/intro.html":  {301, "/docs/intro"},
			"/docs/intro/":      {301, "/docs/intro"},
			"/blog":             {200, "blog"},
			"/blog/":            {200, "blog index"},
			"/blog.html":        {301, "/blog"},
			"/missing":          {404, ""},
			"/missing/":         {404, ""},
			"/blog/index.html":  {301, "/blog/"},
			"/docs/intro?q=a b": {200, "intro"},
		},
		false: {
			"/":                {200, "home"},
			"/index.html":      {200, "home"},
			"/about.html":      {200, "about"},
			"/about":           {404, ""},
			"/docs":            {301, "/docs/"},
			"/docs/":           {200, "docs"},
			"/docs/index.html": {200, "docs"},
			"/about/":          {404, ""},
		},
	}
	for clean, table := range cases {
		sv, _ := site(t, files, Site{CleanURLs: clean}, FileSetOptions{})
		for target, wt := range table {
			target = strings.ReplaceAll(target, " ", "%20")
			w := do(sv, "GET", "env1/web", target)
			got := w.Body.String()
			if wt.status != 200 {
				got = w.Header().Get("Location")
			}
			if w.Code != wt.status || (wt.status != 404 && got != wt.to) {
				t.Errorf("clean=%v %s: %d %q, want %d %q", clean, target, w.Code, got, wt.status, wt.to)
			}
			// Following redirects ends on a page and never visits an address twice.
			seen := map[string]bool{target: true}
			for hop := 0; w.Code/100 == 3; hop++ {
				next := w.Header().Get("Location")
				if seen[next] || hop > 2 {
					t.Errorf("clean=%v %s: redirect loop at %s", clean, target, next)
					break
				}
				seen[next] = true
				w = do(sv, "GET", "env1/web", next)
			}
			if w.Code/100 == 3 {
				continue
			}
			if wt.status/100 == 3 && w.Code != 200 {
				t.Errorf("clean=%v %s: the redirect ends on %d", clean, target, w.Code)
			}
		}
	}
}

func TestSPAFallbackOnlyForPages(t *testing.T) {
	files := map[string]string{"/index.html": "app shell", "/assets/app.3f2a1b9c.js": "js", "/404.html": "custom 404"}
	sv, _ := site(t, files, Site{SPA: true, CleanURLs: true, NotFound: "/404.html"}, FileSetOptions{})
	for _, c := range []struct {
		name, path string
		hdr        []string
		status     int
		body       string
	}{
		{"navigate", "/app/x", []string{"Sec-Fetch-Mode", "navigate"}, 200, "app shell"},
		{"accept html", "/app/x/y", []string{"Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8"}, 200, "app shell"},
		{"document dest", "/settings", []string{"Sec-Fetch-Dest", "document"}, 200, "app shell"},
		{"html path", "/old/page.html", []string{"Sec-Fetch-Mode", "navigate"}, 200, "app shell"},
		{"fetch", "/app/x", []string{"Sec-Fetch-Mode", "cors", "Accept", "text/html"}, 404, "custom 404"},
		{"no hints", "/app/x", []string{"Accept", "*/*"}, 404, "custom 404"},
		{"missing script navigated", "/assets/app.deadbeef.js", []string{"Sec-Fetch-Mode", "navigate"}, 404, "custom 404"},
		{"missing script", "/x.js", []string{"Accept", "text/html"}, 404, "custom 404"},
		{"missing image", "/logo.png", []string{"Sec-Fetch-Dest", "image"}, 404, "custom 404"},
		{"existing asset", "/assets/app.3f2a1b9c.js", nil, 200, "js"},
	} {
		w := do(sv, "GET", "env1/web", c.path, c.hdr...)
		if w.Code != c.status || w.Body.String() != c.body {
			t.Errorf("%s: %d %q, want %d %q", c.name, w.Code, w.Body.String(), c.status, c.body)
		}
	}
	off, _ := site(t, files, Site{CleanURLs: true}, FileSetOptions{})
	if w := do(off, "GET", "env1/web", "/app/x", "Sec-Fetch-Mode", "navigate"); w.Code != 404 || strings.Contains(w.Body.String(), "app shell") {
		t.Fatalf("SPA off: %d %q", w.Code, w.Body.String())
	}
}

// variantSite is a site whose /app.js has a gzip copy (made) and a brotli one (shipped).
func variantSite(t *testing.T) (*Server, string, string) {
	t.Helper()
	var b strings.Builder
	for i := range 300 {
		b.WriteString("console.log('line ")
		b.WriteString(strings.Repeat("x", i%7))
		b.WriteString("');\n")
	}
	js := b.String()
	br := "pretend this is brotli"
	sv, st := site(t, map[string]string{"/app.js": js, "/app.js.br": br}, Site{},
		FileSetOptions{CompressMin: 1, CompressTypes: []string{"text/"}})
	ptr, _ := st.Live("env1", "web")
	m, err := sv.Manifest(ptr.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if f := m.Files["/app.js"]; f.Gzip == "" || f.Br == "" {
		t.Fatalf("variants not made: %+v", f)
	}
	return sv, js, br
}

func TestRangeIdentity(t *testing.T) {
	sv, js, br := variantSite(t)
	w := do(sv, "GET", "env1/web", "/app.js", "Range", "bytes=10-29", "Accept-Encoding", "br, gzip")
	if w.Code != http.StatusPartialContent || w.Body.String() != js[10:30] || w.Header().Get("Content-Encoding") != "" {
		t.Fatalf("range: %d %q enc=%q", w.Code, w.Body.String(), w.Header().Get("Content-Encoding"))
	}
	if cr := w.Header().Get("Content-Range"); cr == "" || !strings.HasPrefix(cr, "bytes 10-29/") {
		t.Fatalf("Content-Range %q", cr)
	}
	// Without a range, the best variant the client accepts.
	w = do(sv, "GET", "env1/web", "/app.js", "Accept-Encoding", "gzip, br")
	if w.Header().Get("Content-Encoding") != "br" || w.Body.String() != br || w.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("br: %q %q vary=%q", w.Header().Get("Content-Encoding"), w.Body.String(), w.Header().Get("Vary"))
	}
	w = do(sv, "GET", "env1/web", "/app.js", "Accept-Encoding", "gzip, br;q=0")
	if w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("br;q=0 still chose %q", w.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	plainJS, _ := io.ReadAll(zr)
	if string(plainJS) != js {
		t.Fatal("the gzip copy does not decompress to the file")
	}
	if w := do(sv, "GET", "env1/web", "/app.js"); w.Header().Get("Content-Encoding") != "" || w.Body.String() != js {
		t.Fatalf("identity: %q", w.Header().Get("Content-Encoding"))
	}
}

func TestConditional(t *testing.T) {
	sv, js, _ := variantSite(t)
	w := do(sv, "GET", "env1/web", "/app.js")
	id := w.Header().Get("ETag")
	if w.Code != 200 || id == "" || w.Header().Get("Last-Modified") != "" {
		t.Fatalf("first GET: %d etag=%q lm=%q", w.Code, id, w.Header().Get("Last-Modified"))
	}
	if w := do(sv, "GET", "env1/web", "/app.js", "If-None-Match", id); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Fatalf("If-None-Match: %d (%d bytes)", w.Code, w.Body.Len())
	}
	gz := do(sv, "GET", "env1/web", "/app.js", "Accept-Encoding", "gzip").Header().Get("ETag")
	br := do(sv, "GET", "env1/web", "/app.js", "Accept-Encoding", "br").Header().Get("ETag")
	if gz == "" || br == "" || gz == id || br == id || gz == br {
		t.Fatalf("variant ETags not distinct: id=%s gz=%s br=%s", id, gz, br)
	}
	if w := do(sv, "GET", "env1/web", "/app.js", "Accept-Encoding", "gzip", "If-None-Match", gz); w.Code != http.StatusNotModified {
		t.Fatalf("gzip If-None-Match: %d", w.Code)
	}
	if w := do(sv, "GET", "env1/web", "/app.js", "Accept-Encoding", "gzip", "If-None-Match", id); w.Code != 200 {
		t.Fatalf("the identity ETag matched the gzip copy: %d", w.Code)
	}
	w = do(sv, "HEAD", "env1/web", "/app.js")
	if w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != strconv.Itoa(len(js)) {
		t.Fatalf("HEAD: %d %d bytes, length %q", w.Code, w.Body.Len(), w.Header().Get("Content-Length"))
	}
	if w := do(sv, "HEAD", "env1/web", "/app.js", "If-None-Match", id); w.Code != http.StatusNotModified {
		t.Fatalf("HEAD If-None-Match: %d", w.Code)
	}
	if w := do(sv, "POST", "env1/web", "/app.js"); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST: %d", w.Code)
	}
}

func TestHashedAssets(t *testing.T) {
	dirs := []string{"assets", "_astro", "_next/static"}
	for p, want := range map[string]bool{
		"/index-BdJ3kL9x.js":                            true, // Vite/Rollup, outside its folder
		"/assets/index-BdJ3kL9x.js":                     true,
		"/assets/index-AbCdEfGh.css":                    true, // no digit, but in a hashed folder
		"/static/js/main.3f2a1b9c.js":                   true, // CRA / webpack
		"/static/js/787.8f2a6b1c.chunk.js":              true,
		"/_next/static/chunks/main-8f7a6b5c4d3e2f10.js": true, // Next.js
		"/_astro/index.Cx7aB2_d.css":                    true, // Astro
		"/index.html":                                   false,
		"/about-us.html":                                false,
		"/my-component-library.js":                      false,
		"/logo.png":                                     false,
		"/jquery-3.7.1.min.js":                          false,
		"/favicon-32x32.png":                            false,
		"/assets/logo.svg":                              false,
		"/fonts/Inter-Regular.woff2":                    false,
	} {
		if got := Hashed(p, dirs); got != want {
			t.Errorf("Hashed(%q) = %v, want %v", p, got, want)
		}
	}
	t.Run("rollup base64url hash with a dash", func(t *testing.T) {
		if !Hashed("/assets/index-B-kqHQzE.js", dirs) {
			t.Fatal("not hashed")
		}
	})
}

func TestCacheHeaders(t *testing.T) {
	const year = 365 * 24 * 3600 * 1000
	files := map[string]string{"/index.html": "home", "/assets/index-BdJ3kL9x.js": "js", "/logo.png": "png", "/404.html": "nf"}
	sv, _ := site(t, files, Site{CacheAssetsMs: year, ImmutableDirs: []string{"assets"}, NotFound: "/404.html"}, FileSetOptions{})
	for p, want := range map[string]string{
		"/assets/index-BdJ3kL9x.js": "public, max-age=31536000, immutable",
		"/":                         "public, max-age=0, must-revalidate",
		"/index.html":               "public, max-age=0, must-revalidate",
		"/logo.png":                 "public, max-age=0, must-revalidate",
		"/missing":                  "public, max-age=0, must-revalidate",
	} {
		if got := do(sv, "GET", "env1/web", p).Header().Get("Cache-Control"); got != want {
			t.Errorf("%s: Cache-Control %q, want %q", p, got, want)
		}
	}
	if w := do(sv, "GET", "env1/web", "/missing"); w.Code != 404 || w.Body.String() != "nf" {
		t.Errorf("not-found page: %d %q", w.Code, w.Body.String())
	}
	off, _ := site(t, files, Site{ImmutableDirs: []string{"assets"}}, FileSetOptions{})
	if got := do(off, "GET", "env1/web", "/assets/index-BdJ3kL9x.js").Header().Get("Cache-Control"); got != "public, max-age=0, must-revalidate" {
		t.Errorf("static.cache.assets 0: %q", got)
	}
	if got := do(off, "GET", "env9/none", "/").Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Kild's own error page: %q", got)
	}
}

func TestRulesApplied(t *testing.T) {
	files := map[string]string{
		"/index.html": "home", "/old.html": "old", "/new.html": "new", "/forced.html": "forced", "/target.html": "target",
		"/_redirects": "/old.html /new.html 301\n/forced.html /target.html 302!\n/rewrite /target.html 200\n/gone /new.html 410\n",
		"/_headers":   "/*\n  X-Test: all\n  X-Frame-Options: DENY\n/new.html\n  ! X-Frame-Options\n",
	}
	sv, st := site(t, files, Site{}, FileSetOptions{})
	ptr, _ := st.Live("env1", "web")
	m, err := sv.Manifest(ptr.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Redirects) != 4 || len(m.Headers) != 2 || len(m.Warnings) != 0 {
		t.Fatalf("rules %d, headers %d, warnings %+v", len(m.Redirects), len(m.Headers), m.Warnings)
	}
	if _, ok := m.Files[RedirectsFile]; ok {
		t.Fatal("_redirects is among the served files")
	}
	for _, c := range []struct {
		path, loc, body string
		status          int
	}{
		{"/old.html", "", "old", 200},             // a file beats a rule that is not forced
		{"/forced.html", "/target.html", "", 302}, // a forced rule beats the file
		{"/rewrite", "", "target", 200},           // a rewrite keeps the address
		{"/gone", "", "new", 410},
		{"/_redirects", "", "", 404},
		{"/_headers", "", "", 404},
	} {
		w := do(sv, "GET", "env1/web", c.path)
		if w.Code != c.status || w.Header().Get("Location") != c.loc || (c.body != "" && w.Body.String() != c.body) {
			t.Errorf("%s: %d %q %q, want %d %q %q", c.path, w.Code, w.Header().Get("Location"), w.Body.String(), c.status, c.loc, c.body)
		}
	}
	w := do(sv, "GET", "env1/web", "/index.html")
	if w.Header().Get("X-Test") != "all" || w.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("headers on /index.html: %v", w.Header())
	}
	w = do(sv, "GET", "env1/web", "/new.html")
	if w.Header().Get("X-Test") != "all" || w.Header().Get("X-Frame-Options") != "" {
		t.Errorf("detach on /new.html: %v", w.Header())
	}

	t.Run("rewrite to an .html file with clean URLs", func(t *testing.T) {
		spa, _ := site(t, map[string]string{"/index.html": "shell", "/_redirects": "/* /index.html 200\n"}, Site{CleanURLs: true}, FileSetOptions{})
		if w := do(spa, "GET", "env1/web", "/app/deep/link"); w.Code != 200 || w.Body.String() != "shell" {
			t.Fatalf("%d %q", w.Code, w.Body.String())
		}
	})
}

func TestControlPaths(t *testing.T) {
	st := newStore(t)
	sv := NewServer(st, 4, discardLog())
	sv.Health = Health{Service: "kild-static-serve", Version: "v1"}
	stopped := make(chan struct{}, 1)
	sv.Token, sv.Stop = "secret-token-secret-token-secret-token", func() { stopped <- struct{}{} }
	if w := do(sv, "GET", "", HealthPath); w.Code != 200 || !strings.Contains(w.Body.String(), `"kild-static-serve"`) {
		t.Fatalf("health: %d %s", w.Code, w.Body.String())
	}
	if w := do(sv, "POST", "", StopPath, TokenHdr, "wrong"); w.Code != http.StatusForbidden {
		t.Fatalf("stop with a wrong token: %d", w.Code)
	}
	if w := do(sv, "POST", "", StopPath, TokenHdr, sv.Token); w.Code != http.StatusAccepted {
		t.Fatalf("stop: %d", w.Code)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop was not called")
	}
	if w := do(sv, "GET", "env1/web", "/"); w.Code != 404 || !strings.Contains(w.Body.String(), "Nothing deployed yet") {
		t.Fatalf("a site with nothing live: %d", w.Code)
	}
	if w := do(sv, "GET", "no-slash", "/"); w.Code != 400 {
		t.Fatalf("bad site header: %d", w.Code)
	}
}
