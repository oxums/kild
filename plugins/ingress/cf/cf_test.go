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
