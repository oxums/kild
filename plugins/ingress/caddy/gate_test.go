package caddy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/geoip"
	"github.com/lu2000luk/kild/core/router/gate"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The edge gate inside n/caddy, in process (as TestRulesServe): rate limits,
// challenges, the reserved path, countries and the body limit.
func TestGateServe(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, "app "+r.URL.Path+" "+r.Header.Get("X-Country")+" "+string(b))
	}))
	defer app.Close()
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "core "+r.URL.RequestURI()+" res="+r.Header.Get(gate.HeaderResource)+" ip="+r.Header.Get(gate.HeaderClientIP)+
			" tok="+r.Header.Get(gate.HeaderToken)+" host="+r.Header.Get(gate.HeaderHost))
	}))
	defer core.Close()
	mmdb := filepath.Join(t.TempDir(), "c.mmdb")
	if err := geoip.WriteTestDB(mmdb, "DBIP-Country-Lite", map[netip.Prefix]string{netip.MustParsePrefix("127.0.0.0/8"): "DE"}, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	key := gate.NewKey("k1")
	gcfg := func(res string) string {
		b, _ := json.Marshal(gate.Config{Resource: res, Keys: []gate.Key{key}, Core: strings.TrimPrefix(core.URL, "http://"), Token: "tok", Clearance: 3600, GeoIP: mmdb})
		return string(b)
	}
	ep := []*ingressv1.Endpoint{{Address: strings.TrimPrefix(app.URL, "http://"), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}
	off := &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}
	cfg, httpPort, _ := testConfig(t, nil)
	r := startRouter(t, cfg)
	snap := &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "limited", Hosts: []string{"limited.localhost"}, Tls: off, Endpoints: ep, GateJson: gcfg("res_l"), MaxBodyBytes: 10,
			RulesJson: `[{"id":"never","when":{"field":"path","op":"prefix","value":"/.kild"},"then":{"type":"block","status":418}},
			             {"id":"de","when":{"field":"country","op":"equals","value":"DE"},"then":{"type":"headers","headers":[{"where":"request","name":"X-Country","value":"de"}]}},
			             {"id":"rl","when":{"field":"path","op":"prefix","value":"/api"},"then":{"type":"rate_limit","rate":2,"per":"minute"}}]`},
		{Id: "challenged", Hosts: []string{"challenged.localhost"}, Tls: off, Endpoints: ep, GateJson: gcfg("res_c"),
			RulesJson: `[{"id":"ch","then":{"type":"challenge"}}]`},
		{Id: "plain", Hosts: []string{"plain.localhost"}, Tls: off, Endpoints: ep},
	}}
	if res, err := r.Validate(context.Background(), connect.NewRequest(&ingressv1.ValidateRequest{Snapshot: snap})); err != nil || len(res.Msg.Diagnostics.GetErrors()) > 0 {
		t.Fatalf("validate: %v %v", err, res.Msg.GetDiagnostics())
	}
	if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap})); err != nil {
		t.Fatal(err)
	}
	waitReady(t, r, "limited", 30*time.Second)
	c := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, host, path, body string, h map[string]string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://127.0.0.1:"+itoa(httpPort)+path, strings.NewReader(body))
		req.Host = host
		for k, v := range h {
			req.Header.Set(k, v)
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s %s%s: %v", method, host, path, err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		return res, string(b)
	}

	// Rate limit, with the country the gate resolved reaching the earlier rule.
	for i := range 2 {
		if res, body := do("GET", "limited.localhost", "/api/x", "", nil); res.StatusCode != 200 || !strings.HasPrefix(body, "app /api/x de") {
			t.Fatalf("request %d: %d %q", i, res.StatusCode, body)
		}
	}
	res, body := do("GET", "limited.localhost", "/api/x", "", map[string]string{"Accept": "application/json", "X-Forwarded-For": "203.0.113.50"})
	if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" || res.Header.Get("RateLimit-Policy") != `"kild";q=2;w=60` || !strings.Contains(body, "rate_limited") {
		t.Fatalf("over the limit (X-Forwarded-For must not give a new bucket): %d %v %q", res.StatusCode, res.Header, body)
	}
	if res, _ := do("GET", "limited.localhost", "/other", "", nil); res.StatusCode != 200 {
		t.Fatalf("outside the rule's condition: %d", res.StatusCode)
	}
	// Body limit: Content-Length over it is refused before the app.
	if res, _ := do("POST", "limited.localhost", "/other", "0123456789abc", nil); res.StatusCode != 413 {
		t.Fatalf("body limit: %d", res.StatusCode)
	}
	if res, body := do("POST", "limited.localhost", "/other", "small", nil); res.StatusCode != 200 || !strings.HasSuffix(body, "small") {
		t.Fatalf("a body under the limit: %d %q", res.StatusCode, body)
	}

	// Edge case 17: the reserved path goes to the core before any rule (the
	// user's 418 rule never runs); on a host without a gate it is the app's.
	if res, body := do("GET", "limited.localhost", "/.kild/challenge?rd=/x", "", map[string]string{gate.HeaderResource: "res_evil"}); res.StatusCode != 200 ||
		!strings.HasPrefix(body, "core /.kild/challenge?rd=/x res=res_l ip=127.0.0.1 tok=tok host=limited.localhost") {
		t.Fatalf("reserved path: %d %q", res.StatusCode, body)
	}
	if _, body := do("GET", "plain.localhost", "/.kild/challenge", "", nil); !strings.HasPrefix(body, "app /.kild/challenge") {
		t.Fatalf("no gate: the core is not reachable there, got %q", body)
	}

	// Challenge: browsers go to the page, programs get 403 (edge case 13 at the router).
	browser := map[string]string{"Accept": "text/html", "User-Agent": "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0"}
	if res, _ := do("GET", "challenged.localhost", "/page?a=1", "", browser); res.StatusCode != 302 || res.Header.Get("Location") != "/.kild/challenge?rd=%2Fpage%3Fa%3D1" {
		t.Fatalf("browser: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	if res, body := do("GET", "challenged.localhost", "/api", "", map[string]string{"Accept": "application/json"}); res.StatusCode != 403 ||
		res.Header.Get("X-Kild-Challenge") != "required" || !strings.Contains(body, "challenge_required") {
		t.Fatalf("program: %d %v %q", res.StatusCode, res.Header, body)
	}
	cl := gate.Sign(key, gate.Clearance{Resource: "res_c", Issued: time.Now().Unix()}.String(), time.Now().Add(time.Hour))
	browser["Cookie"] = gate.ClearanceCookie + "=" + cl
	if res, body := do("GET", "challenged.localhost", "/page", "", browser); res.StatusCode != 200 || !strings.HasPrefix(body, "app /page") {
		t.Fatalf("cleared: %d %q", res.StatusCode, body)
	}
}
