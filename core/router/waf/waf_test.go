package waf

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
)

const sqli = "/search?q=" + "1%27%20OR%20%271%27%3D%271" // 1' OR '1'='1

func mustCheck(t testing.TB, c gate.WAFConfig) *check {
	t.Helper()
	raw, _ := json.Marshal(c)
	ch, err := newCheck(raw)
	if err != nil {
		t.Fatal(err)
	}
	return ch.(*check)
}

func gateReq(r *http.Request) *gate.Request {
	return &gate.Request{GateRequest: router.GateRequest{Method: r.Method, Host: r.Host, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, IP: "203.0.113.7", Header: r.Header, HTTP: r}}
}

func decide(t testing.TB, k *check, r *http.Request) *router.GateAnswer {
	t.Helper()
	return k.Decide(gateReq(r))
}

func TestCatalog(t *testing.T) {
	rs := Rules()
	if len(rs) < 200 {
		t.Fatalf("only %d detection rules parsed", len(rs))
	}
	r, ok := Lookup(942100)
	if !ok || r.Category != "SQL injection" || !strings.Contains(r.Message, "libinjection") || r.Paranoia != 1 || r.File != "REQUEST-942-APPLICATION-ATTACK-SQLI.conf" || r.Line == 0 || r.Severity != "critical" {
		t.Fatalf("942100: %+v %v", r, ok)
	}
	if r, ok := Lookup(942430); !ok || r.Paranoia != 2 {
		t.Fatalf("942430: %+v", r)
	}
	for _, id := range []int{949110, 901001, 905100, 999999} {
		if _, ok := Lookup(id); ok {
			t.Fatalf("%d is not a detection rule", id)
		}
	}
}

// Edge case 1: a known attack in block mode and in detect-only.
func TestBlockAndDetect(t *testing.T) {
	block := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock})
	a := decide(t, block, httptest.NewRequest("GET", sqli, nil))
	if a == nil || a.Status != 403 || a.Tag != "waf" || !strings.HasPrefix(a.Rule, "waf:") || !strings.Contains(a.Rule, "942100") {
		t.Fatalf("block: %+v", a)
	}
	if strings.Contains(a.Body, "942100") {
		t.Fatal("the visitor is not told which rule matched")
	}
	r := httptest.NewRequest("GET", sqli, nil)
	r.Header.Set("Accept", "application/json")
	if a := decide(t, block, r); a.Headers["Content-Type"] != "application/json" || !strings.Contains(a.Body, `"waf_blocked"`) {
		t.Fatalf("json: %+v", a)
	}
	detect := mustCheck(t, gate.WAFConfig{Mode: gate.WAFDetect})
	a = decide(t, detect, httptest.NewRequest("GET", sqli, nil))
	if a == nil || a.Status != 0 || a.Tag != "waf" || !strings.HasPrefix(a.Rule, "waf-detect:") || !strings.Contains(a.Rule, "942100") {
		t.Fatalf("detect: %+v", a)
	}
	if a := decide(t, block, httptest.NewRequest("GET", "/search?q=shoes", nil)); a != nil {
		t.Fatalf("clean request: %+v", a)
	}
	xss := httptest.NewRequest("GET", "/?q="+url.QueryEscape("<script>alert(1)</script>"), nil)
	if a := decide(t, block, xss); a == nil || a.Status != 403 || !strings.Contains(a.Rule, "941") {
		t.Fatalf("xss: %+v", a)
	}
}

// Edge case 2: an excluded rule on its path, and the same rule elsewhere.
func TestExclusionScope(t *testing.T) {
	// Exclude every SQL injection rule the sample hits, on /search only.
	probe := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock})
	rules, hit, _, err := probe.inspect(gateReq(httptest.NewRequest("GET", sqli, nil)))
	if err != nil || !hit {
		t.Fatal(err, hit)
	}
	k := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock, MaxLogRules: 64, Exclusions: []gate.WAFExclusion{{Rules: rules, Path: "/search"}}})
	if a := decide(t, k, httptest.NewRequest("GET", sqli, nil)); a != nil {
		t.Fatalf("excluded on its path: %+v", a)
	}
	if a := decide(t, k, httptest.NewRequest("GET", strings.Replace(sqli, "/search", "/login", 1), nil)); a == nil || a.Status != 403 {
		t.Fatalf("elsewhere: %+v", a)
	}
	// An ambiguous path never borrows a scoped exclusion.
	if a := decide(t, k, httptest.NewRequest("GET", strings.Replace(sqli, "/search", "/search%2F..%2Flogin", 1), nil)); a == nil || a.Status != 403 {
		t.Fatalf("encoded slash: %+v", a)
	}
	// Dot segments resolve before matching: /x/../search is /search.
	if got := (&gate.WAFConfig{Exclusions: []gate.WAFExclusion{{Rules: []int{1}, Path: "/search"}}}).Excluded("/x/../search"); !slices.Equal(got, []int{1}) {
		t.Fatal(got)
	}
	// Prefix and everywhere.
	c := gate.WAFConfig{Exclusions: []gate.WAFExclusion{{Rules: []int{1}, Path: "/api/*"}, {Rules: []int{2}}}}
	if got := c.Excluded("/api/upload"); !slices.Equal(got, []int{1, 2}) {
		t.Fatal(got)
	}
	if got := c.Excluded("/apix"); !slices.Equal(got, []int{2}) {
		t.Fatal(got)
	}
}

// Request bodies: JSON, multipart and form bodies are parsed and inspected.
func TestBodies(t *testing.T) {
	k := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock})
	j := httptest.NewRequest("POST", "/api", strings.NewReader(`{"user":{"name":"1' OR '1'='1"}}`))
	j.Header.Set("Content-Type", "application/json")
	if a := decide(t, k, j); a == nil || a.Status != 403 || !strings.Contains(a.Rule, "942") {
		t.Fatalf("json: %+v", a)
	}
	j = httptest.NewRequest("POST", "/api", strings.NewReader(`{"user":{"name":"Ada"}}`))
	j.Header.Set("Content-Type", "application/vnd.api+json")
	if a := decide(t, k, j); a != nil {
		t.Fatalf("clean +json: %+v", a)
	}
	var mb bytes.Buffer
	w := multipart.NewWriter(&mb)
	_ = w.WriteField("comment", "<script>alert(document.cookie)</script>")
	fw, _ := w.CreateFormFile("file", "a.txt")
	_, _ = fw.Write([]byte("plain text"))
	_ = w.Close()
	m := httptest.NewRequest("POST", "/upload", bytes.NewReader(mb.Bytes()))
	m.Header.Set("Content-Type", w.FormDataContentType())
	if a := decide(t, k, m); a == nil || a.Status != 403 || !strings.Contains(a.Rule, "941") {
		t.Fatalf("multipart: %+v", a)
	}
	f := httptest.NewRequest("POST", "/login", strings.NewReader("user=admin%27--&pw=x"))
	f.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if a := decide(t, k, f); a == nil || a.Status != 403 {
		t.Fatalf("form: %+v", a)
	}
}

// Paranoia levels and the anomaly threshold are settings.
func TestParanoiaAndThreshold(t *testing.T) {
	target := "/?q=" + url.QueryEscape("a(b)c(d)e(f)g(h)i(j)k(l)m")
	pl1 := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock, Paranoia: 1, Threshold: 3, MaxLogRules: 64})
	if rules, _, _, _ := pl1.inspect(gateReq(httptest.NewRequest("GET", target, nil))); slices.Contains(rules, 942430) {
		t.Fatal("942430 runs from paranoia level 2")
	}
	pl2 := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock, Paranoia: 2, Threshold: 3, MaxLogRules: 64})
	rules, hit, _, _ := pl2.inspect(gateReq(httptest.NewRequest("GET", target, nil)))
	if !slices.Contains(rules, 942430) || !hit {
		t.Fatalf("level 2: %v %v", rules, hit)
	}
	high := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock, Threshold: 1000})
	if a := decide(t, high, httptest.NewRequest("GET", sqli, nil)); a != nil {
		t.Fatalf("under a high threshold: %+v", a)
	}
}

// REST methods pass with the default allowed methods; others are refused at level 1.
func TestMethods(t *testing.T) {
	k := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock, Methods: "GET HEAD POST OPTIONS PUT PATCH DELETE"})
	if a := decide(t, k, httptest.NewRequest("DELETE", "/items/1", nil)); a != nil {
		t.Fatalf("DELETE: %+v", a)
	}
	if a := decide(t, k, httptest.NewRequest("TRACK", "/", nil)); a == nil || !strings.Contains(a.Rule, "911100") {
		t.Fatalf("TRACK: %+v", a)
	}
	if _, err := Parse(json.RawMessage(`{"methods":"GET'"}`)); err == nil {
		t.Fatal("a quote in methods is refused")
	}
}

// Body types: the Core Rule Set's list by default (a raw upload is flagged
// by 920420), waf.allowed_content_types to take more, and a bad list refused.
func TestContentTypes(t *testing.T) {
	raw := func() *http.Request {
		r := httptest.NewRequest("POST", "/upload", strings.NewReader("raw upload bytes"))
		r.Header.Set("Content-Type", "application/octet-stream")
		return r
	}
	if a := decide(t, mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock}), raw()); a == nil || !strings.Contains(a.Rule, "920420") {
		t.Fatalf("octet-stream with the CRS list: %+v", a)
	}
	if a := decide(t, mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock, ContentTypes: "application/json application/octet-stream"}), raw()); a != nil {
		t.Fatalf("octet-stream allowed: %+v", a)
	}
	if _, err := Parse(json.RawMessage(`{"contentTypes":"application/json|x"}`)); err == nil {
		t.Fatal("a pipe in content types is refused")
	}
}

type countingReader struct {
	r    io.Reader
	read int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += n
	return n, err
}

// Edge case 4: a large upload streams; only the start is inspected.
func TestLargeUpload(t *testing.T) {
	k := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock, InspectBytes: 1024})
	body := "q=" + strings.Repeat("a", 4096) + "&x=" + url.QueryEscape("1' OR '1'='1")
	src := &countingReader{r: strings.NewReader(body)}
	r := httptest.NewRequest("POST", "/upload", io.NopCloser(src))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if a := decide(t, k, r); a != nil {
		t.Fatalf("the attack past the limit is not inspected: %+v", a)
	}
	if src.read > 1025 {
		t.Fatalf("read %d bytes before the service: no more than the limit and one", src.read)
	}
	got, _ := io.ReadAll(r.Body)
	if string(got) != body {
		t.Fatalf("the service gets the body whole: %d of %d bytes", len(got), len(body))
	}
	// on_oversize block: 413.
	kb := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock, InspectBytes: 1024, OnOversize: gate.WAFBlock})
	if a := decide(t, kb, httptest.NewRequest("POST", "/upload", strings.NewReader(body))); a == nil || a.Status != 413 {
		t.Fatalf("oversize block: %+v", a)
	}
	// Exactly the limit is not over it.
	exact := httptest.NewRequest("POST", "/upload", strings.NewReader("q="+strings.Repeat("b", 1022)))
	exact.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if a := decide(t, kb, exact); a != nil {
		t.Fatalf("exactly the limit: %+v", a)
	}
	// The gate's router.body.max_bytes reader: what was read is inspected,
	// and the service's next read gets the 413 error.
	w := httptest.NewRecorder()
	lim := httptest.NewRequest("POST", "/upload", strings.NewReader(body))
	lim.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	lim.Body = http.MaxBytesReader(w, lim.Body, 2000)
	if a := decide(t, k, lim); a != nil {
		t.Fatalf("limited: %+v", a)
	}
	if _, err := io.ReadAll(lim.Body); err == nil {
		t.Fatal("the body limit still applies after the WAF")
	}
}

type failReader struct{}

func (failReader) Read([]byte) (int, error) { panic("the body of a WebSocket handshake is never read") }

// Edge case 5: a WebSocket upgrade's handshake is checked, its stream is not.
func TestWebSocket(t *testing.T) {
	k := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock})
	ws := func(target string) *http.Request {
		r := httptest.NewRequest("GET", target, nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		r.Body = io.NopCloser(failReader{})
		return r
	}
	if a := decide(t, k, ws("/socket")); a != nil {
		t.Fatalf("clean handshake: %+v", a)
	}
	if a := decide(t, k, ws(strings.Replace(sqli, "/search", "/socket", 1))); a == nil || a.Status != 403 {
		t.Fatalf("attack in the handshake: %+v", a)
	}
}

// Edge case 6: a config that does not compile is refused, and the engine
// that served before stays.
func TestBadConfigKeepsOld(t *testing.T) {
	good := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock, Threshold: 4}) // one critical match (5) blocks
	testDirectives = "SecRule ARGS \"@nosuchoperator x\" \"id:1,phase:2,deny\"\n"
	defer func() { testDirectives = "" }()
	raw, _ := json.Marshal(gate.Config{Checks: map[string]json.RawMessage{"waf": json.RawMessage(`{"mode":"block","threshold":7}`)}})
	err := Prepare(string(raw))
	if err == nil || !strings.Contains(err.Error(), "keeps its previous configuration") {
		t.Fatalf("bad directive: %v", err)
	}
	if a := decide(t, good, httptest.NewRequest("GET", sqli, nil)); a == nil || a.Status != 403 {
		t.Fatalf("the old engine still serves: %+v", a)
	}
	if err := Prepare(`{"checks":{"waf":{"paranoia":9}}}`); err == nil || !strings.Contains(err.Error(), "1 to 4") {
		t.Fatalf("out of range: %v", err)
	}
	if err := Prepare(`{"v":1}`); err != nil {
		t.Fatalf("no waf: %v", err)
	}
}

// The router keeps at most MaxEngines compiled rule sets.
func TestEngineCacheCap(t *testing.T) {
	for th := 20; th < 23; th++ {
		if _, err := Engine(&gate.WAFConfig{Paranoia: 1, Threshold: th, InspectBytes: 1024, MaxEngines: 2}); err != nil {
			t.Fatal(err)
		}
	}
	if n := Engines(); n > 2 {
		t.Fatalf("%d engines kept, cap 2", n)
	}
	a, _ := Engine(&gate.WAFConfig{Paranoia: 1, Threshold: 22, InspectBytes: 1024, MaxEngines: 2})
	b, _ := Engine(&gate.WAFConfig{Paranoia: 1, Threshold: 22, InspectBytes: 1024, MaxEngines: 2, Mode: gate.WAFBlock, Exclusions: []gate.WAFExclusion{{Rules: []int{942100}}}})
	if a != b {
		t.Fatal("mode and exclusions share one engine")
	}
}

// Edge case 8: a panic inside the engine is recovered; waf.on_error applies.
func TestEnginePanic(t *testing.T) {
	testHook = func() { panic("boom") }
	defer func() { testHook = nil }()
	before := Errors.Load()
	pass := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock})
	if a := decide(t, pass, httptest.NewRequest("GET", "/", nil)); a == nil || a.Status != 0 || a.Rule != "waf-error" {
		t.Fatalf("pass: %+v", a)
	}
	block := mustCheck(t, gate.WAFConfig{Mode: gate.WAFBlock, OnError: gate.WAFBlock})
	if a := decide(t, block, httptest.NewRequest("GET", "/", nil)); a == nil || a.Status != 503 || a.Rule != "waf-error" || a.Headers["Retry-After"] == "" {
		t.Fatalf("block: %+v", a)
	}
	if Errors.Load() != before+2 {
		t.Fatal("errors are counted")
	}
}

// A router without the body (the template routers' decision service)
// refuses rather than skipping the firewall.
func TestNoBodyRouterRefuses(t *testing.T) {
	k := mustCheck(t, gate.WAFConfig{})
	a := k.Decide(&gate.Request{GateRequest: router.GateRequest{Method: "GET", Path: "/", Header: http.Header{}}})
	if a == nil || a.Status != 503 || !strings.Contains(a.Body, "n/caddy") {
		t.Fatalf("%+v", a)
	}
	// Kild's own reserved path is not inspected.
	r := httptest.NewRequest("GET", "/.kild/challenge?x="+url.QueryEscape("<script>"), nil)
	g := gateReq(r)
	g.Config = &gate.Config{}
	if a := k.Decide(g); a != nil {
		t.Fatalf("reserved: %+v", a)
	}
}

// Edge case 9: a reload during requests drops none.
func TestReloadInFlight(t *testing.T) {
	g := gate.New()
	cfg := func(th int) string {
		b, _ := json.Marshal(gate.Config{Version: 1, Checks: map[string]json.RawMessage{"waf": json.RawMessage(`{"mode":"block","threshold":` + strconv.Itoa(th) + `}`)}})
		return string(b)
	}
	old, next := cfg(5), cfg(6)
	if err := Prepare(old); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 20 {
				raw := old
				if j > 10 {
					raw = next
				}
				r := httptest.NewRequest("GET", "/search?q=shoes&i="+strconv.Itoa(i), nil)
				if a := g.Checks("r1", raw, router.GateRequest{Method: "GET", Path: "/search", IP: "203.0.113.1", Header: r.Header, HTTP: r}, ""); a != nil && a.Status != 0 {
					errs <- a.Body
				}
			}
		}()
	}
	if err := Prepare(next); err != nil { // the reload compiles while requests run
		t.Fatal(err)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("a request failed during the reload: %s", e)
	}
}

// Edge case 10: the added latency of a plain GET at level 1.
func BenchmarkWAF(b *testing.B) {
	k := mustCheck(b, gate.WAFConfig{Mode: gate.WAFBlock})
	b.ReportAllocs()
	for b.Loop() {
		r := httptest.NewRequest("GET", "/products/42?sort=price&page=2", nil)
		r.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0")
		r.Header.Set("Accept", "text/html")
		if a := k.Decide(gateReq(r)); a != nil {
			b.Fatal(a)
		}
	}
}

// BenchmarkWAFPost is a small JSON POST.
func BenchmarkWAFPost(b *testing.B) {
	k := mustCheck(b, gate.WAFConfig{Mode: gate.WAFBlock})
	for b.Loop() {
		r := httptest.NewRequest("POST", "/api/orders", strings.NewReader(`{"item":42,"qty":2,"note":"leave at the door"}`))
		r.Header.Set("Content-Type", "application/json")
		if a := k.Decide(gateReq(r)); a != nil {
			b.Fatal(a)
		}
	}
}

// BenchmarkCompile is the time to compile one rule set (paid on a reload
// with a new paranoia level or threshold, never on a request).
func BenchmarkCompile(b *testing.B) {
	th := 100
	for b.Loop() {
		th++
		if _, err := Engine(&gate.WAFConfig{Paranoia: 1, Threshold: th, InspectBytes: 1024, MaxEngines: 1}); err != nil {
			b.Fatal(err)
		}
	}
}
