package cf

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/ingress/cf/cftest"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

const zoneName = "conformance.example.com"

func cfg(apiBase, routerURL string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"apiToken":"good-token","zone":%q,"connector":"external","apiBase":%q,"routerUrl":%q,"statusMillis":100}`, zoneName, apiBase, routerURL))
}

func TestConformance(t *testing.T) {
	f := cftest.NewFake(zoneName)
	api := httptest.NewServer(f.Handler())
	defer api.Close()
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "ingress", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: cfg(api.URL, "http://127.0.0.1:80")})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func newTest(t *testing.T, raw json.RawMessage) *exposure {
	t.Helper()
	x, err := newExposure(&sdk.Env{InstanceID: "cf1", StateDir: t.TempDir(), Logger: sdk.NewLogger(&strings.Builder{}, "error")})
	if err != nil {
		t.Fatal(err)
	}
	p := x.plugin()
	if err := p.Configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return x
}

func apply(t *testing.T, x *exposure, gen uint64, routes ...*ingressv1.HttpRoute) error {
	t.Helper()
	_, err := x.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: &ingressv1.RouteSnapshot{Generation: gen, HttpRoutes: routes}}))
	return err
}

func route(id string, hosts ...string) *ingressv1.HttpRoute {
	return &ingressv1.HttpRoute{Id: id, Hosts: hosts, PathPrefix: "/", Exposure: "cf1", Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF},
		Endpoints: []*ingressv1.Endpoint{{Address: "10.0.3.7:8080", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}}
}

// Exit criterion (P3): a service is reachable through the tunnel with no
// public port open. The router stands in as an httptest server on loopback;
// the "internet" request goes to the fake edge, which only knows the DNS
// record and the tunnel's rules n/cf wrote.
func TestReachableThroughTunnel(t *testing.T) {
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "router got Host %s", r.Host)
	}))
	defer router.Close()
	f := cftest.NewFake(zoneName)
	api := httptest.NewServer(f.Handler())
	defer api.Close()
	x := newTest(t, cfg(api.URL, router.URL))
	host := "app." + zoneName
	if err := apply(t, x, 1, route("svc:80:x:cf1", host)); err != nil {
		t.Fatal(err)
	}
	code, body := f.Edge(host, "/")
	if code != 200 || body != "router got Host "+host {
		t.Fatalf("through the tunnel: %d %q, want the router to answer for %s", code, body, host)
	}
	if code, _ := f.Edge("other."+zoneName, "/"); code == 200 {
		t.Error("an unpublished host was reachable")
	}
	st := x.Status(route("svc:80:x:cf1", host))
	if st.State != ingressv1.RouteState_ROUTE_STATE_READY || st.PublicUrls[0] != "https://"+host {
		t.Errorf("status %v, want ready at https://%s", st, host)
	}
	// Unpublishing removes the record Kild made.
	if err := apply(t, x, 2); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.Edge(host, "/"); code == 200 {
		t.Error("host still reachable after its route went away")
	}
}

func TestNeverTouchesForeignRecords(t *testing.T) {
	f := cftest.NewFake(zoneName)
	host := "www." + zoneName
	f.Put(cftest.Record{ID: "theirs", Type: "A", Name: host, Content: "192.0.2.1"})
	api := httptest.NewServer(f.Handler())
	defer api.Close()
	x := newTest(t, cfg(api.URL, "http://127.0.0.1:80"))
	_ = apply(t, x, 1, route("r1", host))
	if recs := f.Records(); recs["theirs"].Content != "192.0.2.1" || len(recs) != 1 {
		t.Fatalf("a record Kild did not make was changed: %v", recs)
	}
	st := x.Status(route("r1", host))
	if st.State != ingressv1.RouteState_ROUTE_STATE_ERROR || !strings.Contains(st.Message, "Kild did not make") {
		t.Errorf("status %v, want an error naming the foreign record", st)
	}
}

func TestValidateNames(t *testing.T) {
	x := newTest(t, cfg("http://127.0.0.1:1", "http://127.0.0.1:80"))
	d := x.Check(&ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{route("r1", zoneName, "a.b."+zoneName, "app.elsewhere.com", "ok."+zoneName)}})
	got := map[string]string{}
	for _, e := range d.Errors {
		got[e.Path] = e.Code
	}
	want := map[string]string{"/httpRoutes/0/hosts/0": "apex", "/httpRoutes/0/hosts/1": "depth", "/httpRoutes/0/hosts/2": "zone"}
	for p, c := range want {
		if got[p] != c {
			t.Errorf("%s: got %q, want %q (all: %v)", p, got[p], c, got)
		}
	}
	if _, ok := got["/httpRoutes/0/hosts/3"]; ok {
		t.Errorf("a name one level below the zone was refused: %v", got)
	}
}

func TestBadTokenExplains(t *testing.T) {
	api := httptest.NewServer(cftest.NewFake(zoneName).Handler())
	defer api.Close()
	x := newTest(t, json.RawMessage(fmt.Sprintf(`{"apiToken":"wrong","zone":%q,"connector":"external","apiBase":%q}`, zoneName, api.URL)))
	err := apply(t, x, 1, route("r1", "app."+zoneName))
	if err == nil || !strings.Contains(err.Error(), "API Tokens") {
		t.Fatalf("got %v, want an error explaining the token permissions", err)
	}
}

// A token Cloudflare cannot read (code 6003): the check says so and what to
// do, without any part of the token.
func TestMalformedTokenExplains(t *testing.T) {
	const token = "kild:enc:v1:c2VjcmV0"
	raw := json.RawMessage(fmt.Sprintf(`{"apiToken":%q,"zone":%q,"connector":"external","apiBase":%q}`, token, zoneName, fakeAPI(t, cftest.NewFake(zoneName))))
	res := newTest(t, raw).test(context.Background(), raw)
	s := res.Steps[0]
	if s.Id != "token" || s.State != "error" || !strings.Contains(s.Message, "code 6003") || !strings.Contains(s.Message, "Paste the whole token again") {
		t.Errorf("token step: %v", s)
	}
	if strings.Contains(fmt.Sprint(res), "c2VjcmV0") {
		t.Errorf("the answer shows the token: %v", res)
	}
}

// ---- the wildcard for generated names (D126) ----

const kildTag = "managed by Kild (n/cf cf1)"

// wcfg is cfg plus extra keys (a JSON object body without braces).
func wcfg(apiBase, routerURL, extra string) json.RawMessage {
	raw := cfg(apiBase, routerURL)
	return json.RawMessage(strings.TrimSuffix(string(raw), "}") + "," + extra + "}")
}

func fakeAPI(t *testing.T, f *cftest.Fake) string {
	t.Helper()
	srv := httptest.NewServer(f.Handler())
	t.Cleanup(srv.Close)
	return srv.URL
}

func echoRouter(t *testing.T) string {
	t.Helper()
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "router got Host %s", r.Host)
	}))
	t.Cleanup(router.Close)
	return router.URL
}

func covering(hosts ...string) cftest.CertPack {
	return cftest.CertPack{ID: "p1", Type: "advanced", Status: "active", Hosts: hosts}
}

func indexOf(ops []string, op string) int {
	for i, o := range ops {
		if o == op {
			return i
		}
	}
	return -1
}

func problem(es *ingressv1.ExposureStatus, code string) *ingressv1.Problem {
	for _, p := range es.Problems {
		if p.Code == code {
			return p
		}
	}
	return nil
}

func TestWildcardRulesAndRecords(t *testing.T) {
	f := cftest.NewFake(zoneName)
	base := "apps." + zoneName
	f.SetPacks(0, covering(zoneName, "*."+base))
	f.Put(cftest.Record{ID: "old", Type: "CNAME", Name: "old." + base, Content: "x.cfargotunnel.com", Proxied: true, Comment: kildTag})
	router := echoRouter(t)
	x := newTest(t, wcfg(fakeAPI(t, f), router, `"wildcard":"`+base+`"`)) // a bare base is normalised
	web, custom := "web."+base, "custom."+zoneName
	if err := apply(t, x, 1, route("svc:80:x:cf1", web), route("t:80:x:cf1", custom)); err != nil {
		t.Fatal(err)
	}
	x.mu.Lock()
	tun := x.st.TunnelID
	x.mu.Unlock()
	rules := f.Rules(tun)
	if len(rules) != 3 || rules[0].Hostname != custom || rules[1].Hostname != "*."+base || rules[2].Service != "http_status:404" {
		t.Fatalf("rules %+v, want others, then *.%s, then the 404", rules, base)
	}
	if rules[1].OriginRequest != nil {
		t.Errorf("the wildcard rule sets %v; cloudflared must keep the visitor's Host", rules[1].OriginRequest)
	}
	ops := f.Ops()
	if c, d := indexOf(ops, "create *."+base), indexOf(ops, "delete old."+base); c < 0 || d < 0 || c > d {
		t.Errorf("ops %v: want the * record created before Kild's old exact record is deleted", ops)
	}
	for _, r := range f.Records() {
		if r.Name == web {
			t.Errorf("a covered host got its own record: %+v", r)
		}
	}
	if code, body := f.Edge(web, "/"); code != 200 || body != "router got Host "+web {
		t.Errorf("through the wildcard: %d %q", code, body)
	}
	if st := x.Status(route("svc:80:x:cf1", web)); st.State != ingressv1.RouteState_ROUTE_STATE_READY {
		t.Errorf("status %v, want ready", st)
	}
	es := x.ExposureStatus()
	if es.Wildcard != "*."+base || es.Certificate != "ok" || len(es.GeneratedBases) != 1 || es.GeneratedBases[0] != base || len(es.Problems) != 0 {
		t.Errorf("exposure status %v", es)
	}
	// The same table again: Cloudflare already has these rules.
	puts := f.Puts()
	if err := apply(t, x, 2, route("svc:80:x:cf1", web), route("t:80:x:cf1", custom)); err != nil {
		t.Fatal(err)
	}
	if f.Puts() != puts {
		t.Errorf("unchanged rules were PUT again (%d → %d)", puts, f.Puts())
	}
}

func TestWildcardForeignExactRecordShadows(t *testing.T) {
	f := cftest.NewFake(zoneName)
	base := "apps." + zoneName
	f.SetPacks(0, covering(zoneName, "*."+base))
	web := "web." + base
	f.Put(cftest.Record{ID: "theirs", Type: "A", Name: web, Content: "192.0.2.1"})
	x := newTest(t, wcfg(fakeAPI(t, f), "http://127.0.0.1:80", `"wildcard":"*.`+base+`"`))
	_ = apply(t, x, 1, route("r1", web))
	st := x.Status(route("r1", web))
	if st.State != ingressv1.RouteState_ROUTE_STATE_ERROR || !strings.Contains(st.Message, "exact record wins over the wildcard") {
		t.Errorf("status %v, want the shadowing error", st)
	}
	if p := problem(x.ExposureStatus(), "record_shadowed"); p == nil || p.Host != web {
		t.Errorf("want a record_shadowed problem for %s: %v", web, x.ExposureStatus().Problems)
	}
	if f.Records()["theirs"].Content != "192.0.2.1" {
		t.Error("a record Kild did not make was changed")
	}
}

func TestWildcardForeignStarRecord(t *testing.T) {
	f := cftest.NewFake(zoneName)
	base := "apps." + zoneName
	f.SetPacks(0, covering(zoneName, "*."+base))
	f.Put(cftest.Record{ID: "theirs", Type: "A", Name: "*." + base, Content: "203.0.113.7"})
	api, router := fakeAPI(t, f), echoRouter(t)
	x := newTest(t, wcfg(api, router, `"wildcard":"*.`+base+`"`))
	web := "web." + base
	if err := apply(t, x, 1, route("r1", web)); err != nil {
		t.Fatal(err)
	}
	// Fallback: the foreign * stays; the name gets its own record, which beats it.
	if r := f.Records()["theirs"]; r.Type != "A" || r.Content != "203.0.113.7" {
		t.Fatalf("the foreign * record was changed without consent: %+v", r)
	}
	if code, _ := f.Edge(web, "/"); code != 200 {
		t.Errorf("fallback record does not reach the tunnel: %d", code)
	}
	if p := problem(x.ExposureStatus(), "wildcard_record_foreign"); p == nil || p.Severity != "warning" || !strings.Contains(p.What, "203.0.113.7") {
		t.Errorf("want a wildcard_record_foreign warning naming the record: %v", x.ExposureStatus().Problems)
	}
	// The admin confirmed: Kild adopts it, then drops the exact record.
	if err := x.configure(context.Background(), wcfg(api, router, `"wildcard":"*.`+base+`","replaceWildcardRecord":true`)); err != nil {
		t.Fatal(err)
	}
	if err := apply(t, x, 2, route("r1", web)); err != nil {
		t.Fatal(err)
	}
	if r := f.Records()["theirs"]; r.Type != "CNAME" || !r.Proxied || r.Comment != kildTag {
		t.Fatalf("the * record was not adopted: %+v", r)
	}
	ops := f.Ops()
	if u, d := indexOf(ops, "update *."+base), indexOf(ops, "delete "+web); u < 0 || d < 0 || u > d {
		t.Errorf("ops %v: want the * record replaced before the exact record goes", ops)
	}
	if code, _ := f.Edge(web, "/"); code != 200 {
		t.Errorf("not reachable through the adopted wildcard: %d", code)
	}
	if problem(x.ExposureStatus(), "wildcard_record_foreign") != nil {
		t.Error("the foreign-record warning stayed after the record was adopted")
	}
}

func TestWildcardCertificate(t *testing.T) {
	for _, tc := range []struct {
		name, wildcard, extra string
		status                int
		packs                 []cftest.CertPack
		state, code, severity string
		hostErr               bool
	}{
		{name: "covered", wildcard: "*.apps." + zoneName, packs: []cftest.CertPack{covering(zoneName, "*.apps."+zoneName)}, state: "ok"},
		{name: "uncovered", wildcard: "*.apps." + zoneName, packs: []cftest.CertPack{{ID: "u", Type: "universal", Status: "active", Hosts: []string{zoneName, "*." + zoneName}}},
			state: "missing", code: "wildcard_cert", severity: "error", hostErr: true},
		{name: "pending pack", wildcard: "*.apps." + zoneName, packs: []cftest.CertPack{{ID: "a", Type: "advanced", Status: "pending_validation", Hosts: []string{zoneName, "*.apps." + zoneName}}},
			state: "missing", code: "wildcard_cert", severity: "error", hostErr: true},
		{name: "403", wildcard: "*.apps." + zoneName, status: 403, state: "unknown", code: "wildcard_cert_unknown", severity: "error", hostErr: true},
		{name: "403 with override", wildcard: "*.apps." + zoneName, status: 403, extra: `,"haveCertificate":true`, state: "override"},
		{name: "zone wildcard, 403", wildcard: "*." + zoneName, status: 403, state: "unknown", code: "wildcard_cert_unknown", severity: "warning"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := cftest.NewFake(zoneName)
			f.SetPacks(tc.status, tc.packs...)
			x := newTest(t, wcfg(fakeAPI(t, f), "http://127.0.0.1:80", `"wildcard":"`+tc.wildcard+`"`+tc.extra))
			web := "web." + wildcardBase(tc.wildcard)
			_ = apply(t, x, 1, route("r1", web))
			es := x.ExposureStatus()
			if es.Certificate != tc.state {
				t.Errorf("certificate %q, want %q", es.Certificate, tc.state)
			}
			p := problem(es, tc.code)
			if tc.code != "" && (p == nil || p.Severity != tc.severity) {
				t.Errorf("problems %v, want %s (%s)", es.Problems, tc.code, tc.severity)
			}
			st := x.Status(route("r1", web))
			if got := st.State == ingressv1.RouteState_ROUTE_STATE_ERROR; got != tc.hostErr {
				t.Errorf("host error %v (%v), want %v", got, st, tc.hostErr)
			}
		})
	}
}

func TestCheckDepthWithWildcard(t *testing.T) {
	x := newTest(t, wcfg("http://127.0.0.1:1", "http://127.0.0.1:80", `"wildcard":"*.apps.`+zoneName+`"`))
	d := x.Check(&ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{route("r1", "web.apps."+zoneName, "a.b.apps."+zoneName, "x.y."+zoneName, "ok."+zoneName)}})
	got := map[string]string{}
	for _, e := range d.Errors {
		got[e.Path] = e.Code
	}
	if got["/httpRoutes/0/hosts/0"] != "" || got["/httpRoutes/0/hosts/3"] != "" {
		t.Errorf("a name the wildcard serves was refused: %v", got)
	}
	if got["/httpRoutes/0/hosts/1"] != "depth" || got["/httpRoutes/0/hosts/2"] != "depth" {
		t.Errorf("deeper names outside the wildcard must keep the depth rule: %v", got)
	}
}

func TestValidateWildcard(t *testing.T) {
	for w, want := range map[string]string{
		"": "", "*.apps." + zoneName: "", "apps." + zoneName: "", "*." + zoneName: "", "*.APPS." + zoneName + ".": "",
		"apps.*." + zoneName: "wildcard_shape", "*.*." + zoneName: "wildcard_shape", "*": "wildcard_shape", "*apps." + zoneName: "wildcard_shape",
		"*.apps.other.com": "wildcard_outside_zone", "*.kild.localhost": "wildcard_outside_zone", "*.apps.home.arpa": "wildcard_outside_zone",
	} {
		raw, _ := json.Marshal(map[string]string{"zone": zoneName, "wildcard": w})
		got := ""
		for _, e := range validateConfig(raw).Errors {
			if e.Path == "/wildcard" {
				got = e.Code
			}
		}
		if got != want {
			t.Errorf("wildcard %q: got %q, want %q", w, got, want)
		}
	}
	raw, _ := json.Marshal(map[string]string{"wildcard": "*.apps.lan"}) // internal even with no zone yet
	if d := validateConfig(raw); len(d.Errors) != 1 || d.Errors[0].Code != "wildcard_outside_zone" {
		t.Errorf("an internal suffix with no zone: %v", d.Errors)
	}
}

func TestTestSteps(t *testing.T) {
	f := cftest.NewFake(zoneName)
	base := "apps." + zoneName
	f.Put(cftest.Record{ID: "w", Type: "A", Name: "*." + base, Content: "203.0.113.7"})
	f.Put(cftest.Record{ID: "s", Type: "A", Name: "shop." + base, Content: "192.0.2.9"})
	f.SetPacks(403)
	f.SetToken("active", true) // account-owned: only /accounts/{id}/tokens/verify knows it
	x, err := newExposure(&sdk.Env{InstanceID: "cf1", StateDir: t.TempDir(), Logger: sdk.NewLogger(&strings.Builder{}, "error")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(x.close)
	api := fakeAPI(t, f)
	res := x.test(context.Background(), wcfg(api, "http://127.0.0.1:80", `"wildcard":"*.`+base+`"`))
	want := []struct{ id, state string }{{"token", "ok"}, {"zone", "ok"}, {"tunnel", "ok"}, {"wildcard_shape", "ok"}, {"wildcard_record", "warn"},
		{"exact_records", "warn"}, {"certificate", "error"}, {"records", "ok"}, {"cloudflared", "skipped"}}
	if len(res.Steps) != len(want) {
		t.Fatalf("steps %v", res.Steps)
	}
	for i, w := range want {
		if s := res.Steps[i]; s.Id != w.id || s.State != w.state || s.Ok != (w.state != "error") {
			t.Errorf("step %d: %s %s (%s; %s), want %s %s", i, s.Id, s.State, s.Name, s.Message, w.id, w.state)
		}
	}
	if res.Ok || !strings.Contains(res.Message, "failed") {
		t.Errorf("result ok=%v %q, want a failure summary", res.Ok, res.Message)
	}
	if s := res.Steps[4]; !strings.Contains(s.Name, "203.0.113.7") || s.Command != "replaceWildcardRecord" {
		t.Errorf("the foreign * step does not describe the record: %v", s)
	}
	if s := res.Steps[5]; !strings.Contains(s.Message, "shop."+base) {
		t.Errorf("the exact-records step does not name them: %v", s)
	}
	if len(f.Ops()) != 0 || f.Puts() != 0 {
		t.Errorf("Test changed Cloudflare: ops %v, puts %d", f.Ops(), f.Puts())
	}
	// An inactive token stops at the first step.
	f.SetToken("disabled", false)
	res = x.test(context.Background(), wcfg(api, "http://127.0.0.1:80", `"wildcard":"*.`+base+`"`))
	if s := res.Steps[0]; s.State != "error" || !strings.Contains(s.Message, "disabled") || !strings.Contains(s.Fix, "API Tokens") || res.Steps[1].State != "skipped" {
		t.Errorf("inactive token: %v", res.Steps)
	}
}

func TestRecordQuotaAndWarning(t *testing.T) {
	f := cftest.NewFake(zoneName)
	f.Put(cftest.Record{ID: "theirs", Type: "A", Name: "www." + zoneName, Content: "192.0.2.1"})
	f.SetQuota(1)
	x := newTest(t, wcfg(fakeAPI(t, f), "http://127.0.0.1:80", `"recordWarn":1`))
	_ = apply(t, x, 1, route("r1", "app."+zoneName))
	st := x.Status(route("r1", "app."+zoneName))
	if st.State != ingressv1.RouteState_ROUTE_STATE_ERROR || !strings.Contains(st.Message, "record quota") || !strings.Contains(st.Message, "Kild owns 0") {
		t.Errorf("status %v, want the quota error with Kild's count", st)
	}
	es := x.ExposureStatus()
	if problem(es, "record_quota") == nil || problem(es, "record_count") == nil || es.DnsRecords != 1 {
		t.Errorf("exposure status %v, want record_quota and record_count", es)
	}
}

func TestMigrateV1(t *testing.T) {
	x, err := newExposure(&sdk.Env{InstanceID: "cf1", StateDir: t.TempDir(), Logger: sdk.NewLogger(&strings.Builder{}, "error")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(x.close)
	p := x.plugin()
	in := json.RawMessage(`{"apiToken":"good-token","zone":"example.com","allowDeepNames":true}`)
	for _, from := range []uint32{1, 2} { // 2 → 3 (D168) only adds the tunnel settings
		out, notes, err := p.Migrate(context.Background(), from, in)
		if err != nil || string(out) != string(in) || len(notes) != 0 || p.Info.ConfigVersion != 3 {
			t.Errorf("migrate %d→3: %s %v %v (version %d), want the config unchanged", from, out, notes, err, p.Info.ConfigVersion)
		}
	}
}
