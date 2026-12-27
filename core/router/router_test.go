package router

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"
)

func mustParse(t *testing.T, s string) []Rule {
	t.Helper()
	rs, err := Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func TestValidate(t *testing.T) {
	limits := Limits{MaxRules: 3, MaxConditions: 2, MaxValues: 2, MaxBodyBytes: 10, MaxPattern: 20}
	cases := []struct {
		name, rules, wantPath string
	}{
		{"ok", `[{"id":"a","when":{"field":"path","op":"prefix","value":"/x"},"then":{"type":"block"}}]`, ""},
		{"bad id", `[{"id":"A B","then":{"type":"block"}}]`, "/0/id"},
		{"duplicate id", `[{"id":"a","then":{"type":"block"}},{"id":"a","then":{"type":"block"}}]`, "/1/id"},
		{"too many rules", `[{"id":"a","then":{"type":"block"}},{"id":"b","then":{"type":"block"}},{"id":"c","then":{"type":"block"}},{"id":"d","then":{"type":"block"}}]`, ""},
		{"bad regex", `[{"id":"a","when":{"field":"path","op":"regex","value":"("},"then":{"type":"block"}}]`, "/0/when"},
		{"long body", `[{"id":"a","then":{"type":"respond","body":"0123456789abc"}}]`, "/0/then"},
		{"protected header", `[{"id":"a","then":{"type":"headers","headers":[{"name":"Content-Length","value":"1"}]}}]`, "/0/then"},
		{"op not for field", `[{"id":"a","when":{"field":"method","op":"regex","value":"G.*"},"then":{"type":"block"}}]`, "/0/when"},
		{"too many values", `[{"id":"a","when":{"field":"method","op":"in","values":["GET","PUT","POST"]},"then":{"type":"block"}}]`, "/0/when"},
		{"too many conditions", `[{"id":"a","when":{"all":[{"field":"path","op":"prefix","value":"/a"},{"field":"path","op":"prefix","value":"/b"},{"field":"path","op":"prefix","value":"/c"}]},"then":{"type":"block"}}]`, "/0/when"},
		{"unknown service", `[{"id":"a","then":{"type":"route","service":"res_x"}}]`, "/0/then"},
		{"unsupported action", `[{"id":"a","then":{"type":"cache","cache":{"mode":"set","ttl":5}}}]`, "/0/then"},
	}
	caps := Caps{Actions: []string{"block", "respond", "headers", "route", "redirect", "rewrite"}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Validate(mustParse(t, c.rules), limits, caps, map[string]bool{"res_ok": true})
			if c.name == "ok" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var es Errors
			if !errors.As(err, &es) || len(es) == 0 {
				t.Fatalf("want errors, got %v", err)
			}
			found := false
			for _, e := range es {
				found = found || strings.HasPrefix(e.Path, c.wantPath)
			}
			if !found {
				t.Fatalf("want an error under %q, got %v", c.wantPath, es)
			}
		})
	}
	if _, err := Parse([]byte(`{`)); err == nil {
		t.Fatal("bad JSON must fail")
	}
}

func TestEvaluate(t *testing.T) {
	rs := mustParse(t, `[
	  {"id":"off","disabled":true,"then":{"type":"block"}},
	  {"id":"hdr","then":{"type":"headers","headers":[{"where":"request","name":"X-A","value":"1"},{"name":"X-R","value":"first"}]}},
	  {"id":"hdr2","then":{"type":"headers","headers":[{"name":"X-R","value":"second"}]}},
	  {"id":"rw","when":{"field":"path","op":"prefix","value":"/v1/"},"then":{"type":"rewrite","pattern":"^/v1/(.*)$","path":"/api/$1"}},
	  {"id":"seen","when":{"all":[{"field":"path","op":"prefix","value":"/api/"},{"field":"header","key":"X-A","op":"equals","value":"1"}]},"then":{"type":"respond","body":"hi","status":202}},
	  {"id":"old","then":{"type":"redirect","status":301,"pattern":"^/old/(.*)$","location":"/new/$1?h={host}"}},
	  {"id":"q","when":{"field":"query","key":"tag","op":"contains","value":"b"},"then":{"type":"block"}},
	  {"id":"ip","when":{"not":true,"field":"ip","op":"cidr","values":["10.0.0.0/8"]},"then":{"type":"route","service":"res_b"}}
	]`)
	if err := Validate(rs, Limits{}, Caps{}, nil); err != nil {
		t.Fatal(err)
	}
	res, err := Evaluate(rs, Request{URL: "https://app.example.com/v1/x?y=1", IP: "10.1.2.3"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "respond" || res.DecidedBy != "seen" || res.Status != 202 || res.Body != "hi" {
		t.Errorf("rewrite then respond: %+v", res)
	}
	if res.ResponseHeaders["X-R"] != "first" {
		t.Errorf("the earlier rule's response header wins: %v", res.ResponseHeaders)
	}
	if !res.Steps[0].Skipped {
		t.Errorf("a disabled rule is skipped: %+v", res.Steps[0])
	}

	res, _ = Evaluate(rs, Request{URL: "https://app.example.com/old/a/b", IP: "10.0.0.1"})
	if res.Outcome != "redirect" || res.Status != 301 || res.Location != "/new/a/b?h=app.example.com" {
		t.Errorf("redirect: %+v", res)
	}
	res, _ = Evaluate(rs, Request{URL: "/x?tag=a&tag=b", IP: "10.0.0.1"})
	if res.Outcome != "block" || res.Status != 403 {
		t.Errorf("query values are joined like Caddy's placeholder: %+v", res)
	}
	res, _ = Evaluate(rs, Request{URL: "/x?z=1", IP: "192.0.2.1"})
	if res.Outcome != "service" || res.Service != "res_b" || res.Path != "/x?z=1" || res.RequestHeaders["X-A"] != "1" {
		t.Errorf("negated cidr routes elsewhere: %+v", res)
	}
}

func TestPagesAndMaintenance(t *testing.T) {
	if got := Fill("<b>{{service}}</b> {{retry_after}} {{state}} {{accent}}", "<web>", 5, "building", "#123456"); got != "<b>&lt;web&gt;</b> 5 Building #123456" {
		t.Errorf("fill escapes the name: %q", got)
	}
	p := Pages{Maintenance: "m"}.Merge(Pages{Maintenance: "def", UpstreamError: "up"})
	if p.Maintenance != "m" || p.UpstreamError != "up" {
		t.Errorf("merge: %+v", p)
	}
	if err := ValidatePages(Pages{UpstreamError: strings.Repeat("x", 11)}, 10); err == nil {
		t.Error("an oversized page must fail")
	}
	now := time.Now()
	later, earlier := now.Add(time.Hour), now.Add(-time.Hour)
	if (Maintenance{Enabled: true, StartsAt: &later}).Active(now) {
		t.Error("not active before the start")
	}
	if !(Maintenance{Enabled: true, StartsAt: &earlier, EndsAt: &later}).Active(now) {
		t.Error("active inside the window")
	}
	if err := ValidateMaintenance(Maintenance{StartsAt: &later, EndsAt: &earlier}, 5); err == nil {
		t.Error("end before start must fail")
	}
	if err := ValidateMaintenance(Maintenance{Bypass: []string{"not-an-ip"}}, 5); err == nil {
		t.Error("a bad bypass address must fail")
	}
	if NormalizeCIDR("192.0.2.7") != "192.0.2.7/32" {
		t.Errorf("a bare address becomes a /32: %q", NormalizeCIDR("192.0.2.7"))
	}
}

func makeCert(t *testing.T, hosts []string, notAfter time.Time) (string, string) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: hosts[0]}, DNSNames: hosts,
		NotBefore: notAfter.Add(-90 * 24 * time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalPKCS8PrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}))
}

func TestParseBundle(t *testing.T) {
	now := time.Now()
	cert, key := makeCert(t, []string{"*.example.com", "example.com"}, now.Add(30*24*time.Hour))
	info, warns, err := ParseBundle(cert, key, []string{"app.example.com", "example.com"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !info.SelfSigned || info.Trusted || len(warns) == 0 || info.KeyType == "" {
		t.Errorf("self-signed: %+v %v", info, warns)
	}
	if _, _, err := ParseBundle(cert, key, []string{"a.b.example.com"}, now); err == nil {
		t.Error("a wildcard covers one label only")
	}
	_, otherKey := makeCert(t, []string{"example.com"}, now.Add(time.Hour))
	if _, _, err := ParseBundle(cert, otherKey, nil, now); err == nil {
		t.Error("a key that does not match must fail")
	}
	old, oldKey := makeCert(t, []string{"example.com"}, now.Add(-time.Hour))
	if _, _, err := ParseBundle(old, oldKey, nil, now); err == nil {
		t.Error("an expired certificate must fail")
	}
	if _, _, err := ParseBundle(key, key, nil, now); err == nil {
		t.Error("a key in the certificate field must fail")
	}
	if !Covers([]string{"*.example.com"}, "x.example.com") || Covers([]string{"*.example.com"}, "example.com") {
		t.Error("covers")
	}
	k, csr, err := NewCSR([]string{"example.com"}, "ecdsa")
	if err != nil || !strings.Contains(k, "PRIVATE KEY") || !strings.Contains(csr, "CERTIFICATE REQUEST") {
		t.Errorf("csr: %v", err)
	}
}

func TestBypassSecret(t *testing.T) {
	a, b := NewBypassSecret(), NewBypassSecret()
	if a == b || !ValidBypassSecret(a) {
		t.Fatalf("secrets %q %q", a, b)
	}
	for _, s := range []string{"", "short", strings.Repeat("a", 129), strings.Repeat("a", 30) + `"`, strings.Repeat("a", 30) + "}", strings.Repeat("a", 30) + ";"} {
		if ValidBypassSecret(s) {
			t.Errorf("%q accepted", s)
		}
	}
}

// Every built-in page shares one self-contained design: no request leaves
// the page, retrying ones count down and others don't, and only the router's
// placeholders are left once the core has filled them.
func TestBuiltinPages(t *testing.T) {
	for _, retry := range []bool{true, false} {
		b := BuiltinPages(retry)
		for name, page := range map[string]string{"upstreamError": b.UpstreamError, "deploying": b.Deploying, "waking": b.Waking, "maintenance": b.Maintenance, "building": b.Building, "failed": b.Failed, "notFound": NotFoundPage()} {
			if len(page) > 20<<10 {
				t.Errorf("%s: %d bytes, keep built-in pages under 20 KB", name, len(page))
			}
			if err := ValidatePages(Pages{Building: page}, 64<<10); err != nil && name != "notFound" {
				t.Errorf("%s: Kild's own page must pass as a custom one (Start from Kild's page): %v", name, err)
			}
			for _, ext := range []string{"http://", "https://", "src=\"//", "url(//"} {
				if strings.Contains(page, ext) {
					t.Errorf("%s: makes an external request (%s)", name, ext)
				}
			}
			if strings.Contains(page, "[[title]]") || strings.Contains(page, "[[kind]]") || strings.Contains(page, "<!--retry") {
				t.Errorf("%s: template markers left", name)
			}
			counts := strings.Contains(page, `id="n"`)
			if want := (retry || name == "building") && name != "notFound"; counts != want {
				t.Errorf("%s (retry %v): countdown %v, want %v", name, retry, counts, want)
			}
		}
	}
	b := BuiltinPages(true)
	if got := Fill(b.Building, "web", 7, "deploying", "#abcdef"); !strings.Contains(got, `<h1 id="t">Deploying</h1>`) || !strings.Contains(got, `data-retry="7"`) ||
		!strings.Contains(got, "color:#abcdef") || !strings.Contains(got, `content="7"`) {
		t.Error("the building page shows the state, the accent and the retry interval")
	}
	if !strings.Contains(Fill(b.UpstreamError, "web", 10, "", DefaultAccent), "<h1 id=\"t\">{{status}}</h1>") {
		t.Error("the not responding page's title is the status code (the router fills {{status}})")
	}
	if nf := NotFoundPage(); !strings.Contains(nf, "{{host}}") || strings.Contains(nf, "{{service}}") || strings.Contains(nf, "{{accent}}") {
		t.Error("the not found page leaves only the router's placeholders")
	}
	if !strings.Contains(Fill(b.Failed, "web", 0, "failed", DefaultAccent), `<h1 id="t">Deploy failed</h1>`) {
		t.Error("the deploy failed page's title")
	}
	for state, want := range map[string]string{"queued": "Waiting", "waiting": "Waiting", "building": "Building", "deploying": "Deploying", "starting": "Starting", "failed": "Deploy failed"} {
		if got := StateTitle(state); got != want {
			t.Errorf("StateTitle(%s) = %s, want %s", state, got, want)
		}
	}
}

func TestIsBrowser(t *testing.T) {
	page := "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
	for _, c := range []struct {
		ua, accept string
		want       bool
	}{
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36", page, true},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15", page, true},
		{"Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0", page, true},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1", page, true},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/131.0 Safari/537.36", "application/json", false}, // the app's own fetch()
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/131.0 Safari/537.36", "*/*", false},
		{"curl/8.5.0", page, false},
		{"Wget/1.21.4", page, false},
		{"python-requests/2.32.3", page, false},
		{"Go-http-client/1.1", page, false},
		{"okhttp/4.12.0", page, false},
		{"axios/1.7.7", page, false},
		{"node-fetch/1.0 (+https://github.com/bitinn/node-fetch)", page, false},
		{"PostmanRuntime/7.42.0", page, false},
		{"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)", page, false},
		{"Mozilla/5.0 (compatible; bingbot/2.0; +http://www.bing.com/bingbot.htm)", page, false},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/131.0 Safari/537.36", page, false},
		{"facebookexternalhit/1.1 (+http://www.facebook.com/externalhit_uatext.php)", page, false},
		{"Mozilla/5.0 (compatible; UptimeRobot/2.0; http://www.uptimerobot.com/)", page, false},
		{"", page, false},
	} {
		if got := IsBrowser(c.ua, c.accept); got != c.want {
			t.Errorf("IsBrowser(%q, %q) = %v, want %v", c.ua, c.accept, got, c.want)
		}
	}
}

// The web's "Allow CORS" preset (web/src/router/logic.ts): headers first, so the
// preflight answer carries Access-Control-Allow-Origin too.
func TestCORSPreset(t *testing.T) {
	rs := mustParse(t, `[
	  {"id":"cors-headers","then":{"type":"headers","headers":[{"where":"response","op":"set","name":"Access-Control-Allow-Origin","value":"*"},{"where":"response","op":"set","name":"Access-Control-Expose-Headers","value":"*"}]}},
	  {"id":"cors-preflight","when":{"field":"method","op":"equals","value":"OPTIONS"},"then":{"type":"respond","status":204,"headers":[{"where":"response","op":"set","name":"Access-Control-Allow-Methods","value":"GET, POST, PUT, PATCH, DELETE, OPTIONS"},{"where":"response","op":"set","name":"Access-Control-Allow-Headers","value":"*"},{"where":"response","op":"set","name":"Access-Control-Max-Age","value":"86400"}]}}
	]`)
	if err := Validate(rs, Limits{}, Caps{}, nil); err != nil {
		t.Fatal(err)
	}
	pre, err := Evaluate(rs, Request{Method: "OPTIONS", URL: "https://app.example.com/api"})
	if err != nil {
		t.Fatal(err)
	}
	if pre.Outcome != "respond" || pre.Status != 204 || pre.ResponseHeaders["Access-Control-Allow-Origin"] != "*" || pre.ResponseHeaders["Access-Control-Allow-Methods"] == "" {
		t.Fatalf("preflight: %+v", pre)
	}
	get, err := Evaluate(rs, Request{URL: "https://app.example.com/api"})
	if err != nil {
		t.Fatal(err)
	}
	if get.Outcome != "service" || get.ResponseHeaders["Access-Control-Allow-Origin"] != "*" {
		t.Fatalf("get: %+v", get)
	}
}

// A waking page of the user's own loads again by itself; one that does already is left alone.
func TestRefreshing(t *testing.T) {
	if got := Fill(Refreshing("<h1>One moment</h1>"), "web", 7, "", ""); got != `<h1>One moment</h1><meta http-equiv="refresh" content="7">` {
		t.Error(got)
	}
	for _, own := range []string{BuiltinPages(true).Waking, `<META HTTP-EQUIV="refresh" content="3">hi`} {
		if Refreshing(own) != own {
			t.Errorf("a second refresh in %.60s", own)
		}
	}
	if p := WakeFailedPage("No room.", ""); strings.Contains(p, "Open the deploy logs") || strings.Contains(p, `id="n"`) || strings.Contains(p, "<script>") {
		t.Error("the failed page asks again by itself, or offers a stranger the logs")
	}
	if p := WakeFailedPage("No room.", `https://k/?a="b`); !strings.Contains(p, `href="https://k/?a=&#34;b"`) {
		t.Error("the link to the logs")
	}
}
