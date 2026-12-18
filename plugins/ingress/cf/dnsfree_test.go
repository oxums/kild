package cf

// DNS-free mode (D137): Kild never writes DNS, checks the * record the admin
// made, and refuses names the wildcard can't serve.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/ingress/cf/cftest"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func dnsFreeCfg(api, router, wildcard, extra string) json.RawMessage {
	return wcfg(api, router, `"dnsFree":true,"wildcard":"`+wildcard+`"`+extra)
}

func tunnelOf(x *exposure) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.st.TunnelID
}

func TestDNSFreeNeverWritesDNS(t *testing.T) {
	f := cftest.NewFake(zoneName)
	base := "apps." + zoneName
	f.SetPacks(0, covering(zoneName, "*."+base))
	// A per-name record Kild made before the switch: left alone, and reported.
	f.Put(cftest.Record{ID: "old", Type: "CNAME", Name: "old." + zoneName, Content: "x.cfargotunnel.com", Proxied: true, Comment: kildTag})
	router := echoRouter(t)
	x := newTest(t, dnsFreeCfg(fakeAPI(t, f), router, "*."+base, ""))
	web := "web." + base
	if err := apply(t, x, 1, route("r1", web)); err != nil {
		t.Fatal(err)
	}
	tun := tunnelOf(x)
	target := tun + ".cfargotunnel.com"
	rules := f.Rules(tun)
	if len(rules) != 2 || rules[0].Hostname != "*."+base || rules[1].Service != "http_status:404" {
		t.Fatalf("rules %+v, want only the wildcard rule and the 404", rules)
	}
	es := x.ExposureStatus()
	if es.WildcardRecord != "missing" || es.RecordTarget != target {
		t.Errorf("wildcard record %q target %q, want missing and %s", es.WildcardRecord, es.RecordTarget, target)
	}
	if p := problem(es, "wildcard_record_missing"); p == nil || p.Severity != "error" || !strings.Contains(p.Command, target) || !strings.Contains(p.Fix, "Proxied") {
		t.Errorf("want a wildcard_record_missing error with the record to create: %v", es.Problems)
	}
	if st := x.Status(route("r1", web)); st.State != ingressv1.RouteState_ROUTE_STATE_ERROR || !strings.Contains(st.Message, "no *."+base+" record") {
		t.Errorf("status %v, want an error until the record exists", st)
	}

	// The admin makes the record: the next sync verifies it.
	f.Put(cftest.Record{ID: "theirs", Type: "CNAME", Name: "*." + base, Content: target, Proxied: true})
	if err := apply(t, x, 2, route("r1", web)); err != nil {
		t.Fatal(err)
	}
	if st := x.Status(route("r1", web)); st.State != ingressv1.RouteState_ROUTE_STATE_READY {
		t.Errorf("status %v, want ready", st)
	}
	if code, body := f.Edge(web, "/"); code != 200 || body != "router got Host "+web {
		t.Errorf("through the admin's wildcard: %d %q", code, body)
	}
	es = x.ExposureStatus()
	if es.WildcardRecord != "ok" || problem(es, "wildcard_record_missing") != nil {
		t.Errorf("exposure status %v, want the record verified", es)
	}
	if p := problem(es, "kild_records_left"); p == nil || !strings.Contains(p.Why, "old."+zoneName) {
		t.Errorf("want the old Kild record reported, not deleted: %v", es.Problems)
	}
	if ops := f.Ops(); len(ops) != 0 {
		t.Errorf("DNS-free mode wrote DNS: %v", ops)
	}
	if _, ok := f.Records()["old"]; !ok {
		t.Error("an old Kild record was deleted in DNS-free mode")
	}
}

func TestDNSFreeRefusesNamesOutside(t *testing.T) {
	base := "apps." + zoneName
	x := newTest(t, dnsFreeCfg("http://127.0.0.1:1", "http://127.0.0.1:80", "*."+base, ""))
	d := x.Check(&ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{route("r1", "web."+base, "app."+zoneName, "a.b."+base, "*."+base, zoneName)}})
	got := map[string]string{}
	msg := map[string]string{}
	for _, e := range d.Errors {
		got[e.Path], msg[e.Path] = e.Code, e.Message
	}
	want := map[string]string{"/httpRoutes/0/hosts/0": "", "/httpRoutes/0/hosts/1": "dns_free", "/httpRoutes/0/hosts/2": "dns_free", "/httpRoutes/0/hosts/3": "", "/httpRoutes/0/hosts/4": "apex"}
	for p, c := range want {
		if got[p] != c {
			t.Errorf("%s: got %q, want %q (all: %v)", p, got[p], c, got)
		}
	}
	if m := msg["/httpRoutes/0/hosts/1"]; !strings.Contains(m, "app."+base) || !strings.Contains(m, "turn DNS-free off") {
		t.Errorf("the refusal must suggest a name under the wildcard and the way out: %q", m)
	}
}

func TestDNSFreeWrongRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		rec  func(target string) cftest.Record
		why  string
	}{
		{"not proxied", func(target string) cftest.Record { return cftest.Record{ID: "w", Type: "CNAME", Content: target} }, "proxied"},
		{"an A record", func(string) cftest.Record { return cftest.Record{ID: "w", Type: "A", Content: "203.0.113.7"} }, "203.0.113.7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := cftest.NewFake(zoneName)
			f.SetPacks(0, covering(zoneName, "*."+zoneName))
			x := newTest(t, dnsFreeCfg(fakeAPI(t, f), "http://127.0.0.1:80", "*."+zoneName, ""))
			web := "web." + zoneName
			_ = apply(t, x, 1, route("r1", web))
			r := tc.rec(tunnelOf(x) + ".cfargotunnel.com")
			r.Name = "*." + zoneName
			f.Put(r)
			_ = apply(t, x, 2, route("r1", web))
			es := x.ExposureStatus()
			if p := problem(es, "wildcard_record_wrong"); es.WildcardRecord != "wrong" || p == nil || !strings.Contains(p.What+p.Why, tc.why) {
				t.Errorf("exposure status %v, want wrong naming %q", es, tc.why)
			}
			if st := x.Status(route("r1", web)); st.State != ingressv1.RouteState_ROUTE_STATE_ERROR {
				t.Errorf("status %v, want an error", st)
			}
			if f.Records()["w"].Type != r.Type || len(f.Ops()) != 0 {
				t.Errorf("DNS-free mode changed the admin's record: %v", f.Ops())
			}
		})
	}
}

func TestDNSFreeUnverified(t *testing.T) {
	f := cftest.NewFake(zoneName)
	f.SetPacks(0, covering(zoneName, "*."+zoneName))
	f.SetDNSRead(403)
	x := newTest(t, dnsFreeCfg(fakeAPI(t, f), "http://127.0.0.1:80", "*."+zoneName, ""))
	web := "web." + zoneName
	if err := apply(t, x, 1, route("r1", web)); err != nil {
		t.Fatal(err)
	}
	st := x.Status(route("r1", web))
	if st.State != ingressv1.RouteState_ROUTE_STATE_READY || !strings.Contains(st.Hosts[0].Message, "unverified") || !strings.Contains(st.Hosts[0].Message, "DNS → Read") {
		t.Errorf("status %v, want ready with an unverified note naming the permission", st)
	}
	es := x.ExposureStatus()
	if p := problem(es, "wildcard_record_unknown"); es.WildcardRecord != "unknown" || p == nil || p.Severity != "warning" {
		t.Errorf("exposure status %v, want unknown with a warning", es)
	}
}

func TestDNSFreeTunnelOnlyToken(t *testing.T) {
	f := cftest.NewFake(zoneName)
	api := fakeAPI(t, f)
	raw := func(extra string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"apiToken":%q,"zone":%q,"connector":"external","apiBase":%q,"statusMillis":100,"dnsFree":true,"wildcard":"*.%s"%s}`,
			cftest.TunnelToken, zoneName, api, zoneName, extra))
	}
	// Several accounts and no accountId: the error says which setting fixes it.
	f.SetAccounts("a1", "a2")
	x := newTest(t, raw(""))
	web := "web." + zoneName
	if err := apply(t, x, 1, route("r1", web)); err == nil || !strings.Contains(err.Error(), "Account ID") || !strings.Contains(err.Error(), "2 accounts") {
		t.Fatalf("got %v, want an error asking for the Account ID", err)
	}
	// With the account named, the tunnel works without any zone permission.
	if err := x.configure(context.Background(), raw(`,"accountId":"a1"`)); err != nil {
		t.Fatal(err)
	}
	if err := apply(t, x, 2, route("r1", web)); err != nil {
		t.Fatal(err)
	}
	if tunnelOf(x) == "" || len(f.Rules(tunnelOf(x))) != 2 {
		t.Fatalf("tunnel %q rules %v, want the tunnel and its wildcard rule", tunnelOf(x), f.Rules(tunnelOf(x)))
	}
	es := x.ExposureStatus()
	if es.WildcardRecord != "unknown" || es.Certificate != "unknown" || es.RecordTarget == "" {
		t.Errorf("exposure status %v, want an unverified record and certificate, and the target", es)
	}
	if st := x.Status(route("r1", web)); st.State != ingressv1.RouteState_ROUTE_STATE_READY || !strings.Contains(st.Hosts[0].Message, "Zone → Zone → Read") {
		t.Errorf("status %v, want ready, noting the missing zone permission", st)
	}
	// One account: found without the setting.
	f.SetAccounts("a1")
	y := newTest(t, raw(""))
	if err := apply(t, y, 1, route("r1", web)); err != nil {
		t.Fatalf("with one account: %v", err)
	}
	if len(f.Ops()) != 0 {
		t.Errorf("DNS-free mode wrote DNS: %v", f.Ops())
	}
}

func TestDNSFreeSwitchOff(t *testing.T) {
	f := cftest.NewFake(zoneName)
	f.SetPacks(0, covering(zoneName, "*."+zoneName))
	api, router := fakeAPI(t, f), echoRouter(t)
	x := newTest(t, dnsFreeCfg(api, router, "*."+zoneName, ""))
	web := "web." + zoneName
	_ = apply(t, x, 1, route("r1", web))
	f.Put(cftest.Record{ID: "theirs", Type: "CNAME", Name: "*." + zoneName, Content: tunnelOf(x) + ".cfargotunnel.com", Proxied: true})
	// Off: Kild manages DNS again, and keeps the admin's * record, which already serves the tunnel.
	if err := x.configure(context.Background(), wcfg(api, router, `"wildcard":"*.`+zoneName+`"`)); err != nil {
		t.Fatal(err)
	}
	if err := apply(t, x, 2, route("r1", web)); err != nil {
		t.Fatal(err)
	}
	if ops := f.Ops(); indexOf(ops, "create *."+zoneName) >= 0 || indexOf(ops, "update *."+zoneName) >= 0 {
		t.Errorf("ops %v: the admin's correct * record was touched", ops)
	}
	if problem(x.ExposureStatus(), "wildcard_record_foreign") != nil || x.ExposureStatus().WildcardRecord != "" {
		t.Errorf("exposure status %v: the admin's record pointing at the tunnel is not foreign", x.ExposureStatus())
	}
	if code, _ := f.Edge(web, "/"); code != 200 {
		t.Errorf("not reachable after switching off: %d", code)
	}
}

func TestDNSFreeValidate(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  map[string]any
		path string
		code string
	}{
		"no wildcard":   {map[string]any{"zone": zoneName, "dnsFree": true}, "/wildcard", "required"},
		"with wildcard": {map[string]any{"zone": zoneName, "dnsFree": true, "wildcard": "*." + zoneName}, "", ""},
		"bad account":   {map[string]any{"zone": zoneName, "accountId": "not-an-id"}, "/accountId", "format"},
		"good account":  {map[string]any{"zone": zoneName, "accountId": strings.Repeat("ab", 16)}, "", ""},
	} {
		raw, _ := json.Marshal(tc.cfg)
		d := validateConfig(raw)
		if tc.path == "" {
			if len(d.Errors) != 0 {
				t.Errorf("%s: %v, want none", name, d.Errors)
			}
			continue
		}
		if len(d.Errors) != 1 || d.Errors[0].Path != tc.path || d.Errors[0].Code != tc.code {
			t.Errorf("%s: %v, want %s %s", name, d.Errors, tc.path, tc.code)
		}
	}
}

func TestDNSFreeTestSteps(t *testing.T) {
	f := cftest.NewFake(zoneName)
	x, err := newExposure(&sdk.Env{InstanceID: "cf1", StateDir: t.TempDir(), Logger: sdk.NewLogger(&strings.Builder{}, "error")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(x.close)
	raw := json.RawMessage(fmt.Sprintf(`{"apiToken":%q,"zone":%q,"connector":"external","apiBase":%q,"dnsFree":true,"wildcard":"*.%s"}`, cftest.TunnelToken, zoneName, fakeAPI(t, f), zoneName))
	res := x.test(context.Background(), raw)
	want := []struct{ id, state string }{{"token", "ok"}, {"zone", "warn"}, {"tunnel", "ok"}, {"wildcard_shape", "ok"}, {"wildcard_record", "ok"},
		{"exact_records", "skipped"}, {"certificate", "warn"}, {"records", "skipped"}, {"cloudflared", "skipped"}}
	if len(res.Steps) != len(want) {
		t.Fatalf("steps %v", res.Steps)
	}
	for i, w := range want {
		if s := res.Steps[i]; s.Id != w.id || s.State != w.state {
			t.Errorf("step %d: %s %s (%s; %s), want %s %s", i, s.Id, s.State, s.Name, s.Message, w.id, w.state)
		}
	}
	if !res.Ok {
		t.Errorf("a tunnel-only token must pass in DNS-free mode: %s", res.Message)
	}
	// No wildcard: refused with the fix.
	raw = json.RawMessage(fmt.Sprintf(`{"apiToken":%q,"zone":%q,"connector":"external","apiBase":%q,"dnsFree":true}`, cftest.Token, zoneName, fakeAPI(t, f)))
	if res = x.test(context.Background(), raw); res.Ok || res.Steps[3].Id != "wildcard_shape" || res.Steps[3].State != "error" {
		t.Errorf("no wildcard in DNS-free mode: %v", res.Steps)
	}
	if len(f.Ops()) != 0 || f.Puts() != 0 {
		t.Errorf("Test changed Cloudflare: ops %v, puts %d", f.Ops(), f.Puts())
	}
}
