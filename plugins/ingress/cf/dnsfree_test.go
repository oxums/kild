package cf

// DNS-free mode (D137): Kild never writes DNS, checks the * record the admin
// made, and refuses names the wildcard can't serve.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/ingress/cf/cftest"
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
