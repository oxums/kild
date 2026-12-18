package ts

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/tailscale"
	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

// The test binary doubles as the tailscale CLI (tailscaletest): no test
// talks to a real tailscaled.
func TestMain(m *testing.M) {
	tailscaletest.Main()
	os.Exit(m.Run())
}

const tailnet = "tail1234.ts.net"

func cfg(cli, router string, funnel bool) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"cliPath":%q,"routerUrl":%q,"funnel":%t,"statusMillis":100,"retrySeconds":5}`, cli, router, funnel))
}

func TestConformance(t *testing.T) {
	f := tailscaletest.New(t, tailscaletest.Running())
	// The suite's hosts are <name>.conformance.example.com: the override makes them tailnet names (Tailscale Services).
	raw := json.RawMessage(fmt.Sprintf(`{"cliPath":%q,"tailnetDomain":"conformance.example.com","statusMillis":100,"retrySeconds":5}`, f.CLI))
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "ingress", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: raw})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func start(t *testing.T, raw json.RawMessage) *exposure {
	t.Helper()
	x, err := newExposure(&sdk.Env{InstanceID: "ts1", StateDir: t.TempDir(), Logger: sdk.NewLogger(&strings.Builder{}, "error")})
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

func apply(t *testing.T, x *exposure, gen uint64, hosts ...string) *ingressv1.HttpRoute {
	t.Helper()
	rt := &ingressv1.HttpRoute{Id: "svc:80:x:ts1", Hosts: hosts, PathPrefix: "/", Exposure: "ts1",
		Endpoints: []*ingressv1.Endpoint{{Address: "10.0.3.7:8080", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}}
	snap := &ingressv1.RouteSnapshot{Generation: gen}
	if len(hosts) > 0 {
		snap.HttpRoutes = []*ingressv1.HttpRoute{rt}
	}
	if _, err := x.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap})); err != nil {
		t.Fatal(err)
	}
	return rt
}

func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Exit criterion (P3), on the host's own Tailscale (D109): the machine's
// name is published with tailscale serve to the router, keeping no port of
// Kild's own open; other names become Tailscale Services; unpublishing
// removes only what Kild made.
func TestPublishThroughHostTailscale(t *testing.T) {
	f := tailscaletest.New(t, tailscaletest.Running())
	router := "http://127.0.0.1:18080"
	x := start(t, cfg(f.CLI, router, false))
	self := "kild-host." + tailnet
	rt := apply(t, x, 1, self, "app."+tailnet)
	wait(t, "ready", func() bool { return x.Status(rt).State == ingressv1.RouteState_ROUTE_STATE_READY })
	st := f.Get(t)
	// tailscaled proxies to the origin front (D140), which forwards to the router.
	if front := x.front.URL(); !strings.HasPrefix(front, "http://127.0.0.1:") || tailscale.Root(st.Serve.Web, self+":443") != "proxy "+front {
		t.Errorf("machine name serves %q, want the origin front %s", tailscale.Root(st.Serve.Web, self+":443"), front)
	}
	if st.Serve.Services["svc:app"] == nil {
		t.Errorf("app is not a Tailscale Service: %+v", st.Serve.Services)
	}
	if u := x.Status(rt).PublicUrls; len(u) != 2 || u[0] != "https://"+self {
		t.Errorf("public URLs %v", u)
	}

	apply(t, x, 2)
	wait(t, "unpublished", func() bool { return len(x.hosts()) == 0 })
	st = f.Get(t)
	if len(st.Serve.Web) != 0 || len(st.Serve.Services) != 0 {
		t.Errorf("left behind: %+v", st.Serve)
	}
}

// A handler someone else made is never replaced; Funnel and the problems
// tailscaled reports show up in the route's status with their fix.
func TestConflictsAndProblems(t *testing.T) {
	f := tailscaletest.New(t, tailscaletest.Running())
	self := "kild-host." + tailnet
	f.Edit(t, func(s *tailscaletest.State) {
		s.Serve.Web = map[string]*tailscale.WebServer{self + ":443": {Handlers: map[string]*tailscale.Handler{"/": {Proxy: "http://127.0.0.1:3000"}}}}
	})
	x := start(t, cfg(f.CLI, "http://127.0.0.1:80", true))
	rt := apply(t, x, 1, self)
	wait(t, "conflict", func() bool { return strings.Contains(x.Status(rt).Message, "already serves") })
	if got := tailscale.Root(f.Get(t).Serve.Web, self+":443"); got != "proxy http://127.0.0.1:3000" {
		t.Fatalf("the user's handler was replaced: %q", got)
	}

	// Freed: Kild publishes it, through Funnel.
	f.Edit(t, func(s *tailscaletest.State) { s.Serve.Web = nil })
	x.kick <- struct{}{}
	wait(t, "funnel", func() bool { return f.Get(t).Serve.AllowFunnel[self+":443"] })

	// Not the operator, then tailscaled down: the status says how to fix it.
	f.Edit(t, func(s *tailscaletest.State) { s.Serve = tailscale.ServeConfig{}; s.Deny = true })
	x.kick <- struct{}{}
	wait(t, "denied", func() bool { return strings.Contains(x.Status(rt).Message, "--operator=") })
	f.Edit(t, func(s *tailscaletest.State) { s.Down = true })
	x.kick <- struct{}{}
	wait(t, "down", func() bool {
		return strings.Contains(x.Status(rt).Message, "systemctl enable --now tailscaled") || strings.Contains(x.Status(rt).Message, "Tailscale app")
	})
	if x.plugin().Health(context.Background()) == nil {
		t.Error("healthy while tailscaled is down")
	}
}

func TestCheckNames(t *testing.T) {
	x, _ := newExposure(&sdk.Env{InstanceID: "ts1", Logger: sdk.NewLogger(&strings.Builder{}, "error")})
	if _, err := x.cfg.Set(json.RawMessage(`{"tailnetDomain":"` + tailnet + `"}`)); err != nil {
		t.Fatal(err)
	}
	d := x.Check(&ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{{Id: "r", Hosts: []string{"a.b." + tailnet, "*." + tailnet, "x.other.net", "ok." + tailnet}}}})
	got := map[string]string{}
	for _, e := range d.Errors {
		got[e.Path] = e.Code
	}
	for p, c := range map[string]string{"/httpRoutes/0/hosts/0": "depth", "/httpRoutes/0/hosts/1": "wildcard", "/httpRoutes/0/hosts/2": "domain"} {
		if got[p] != c {
			t.Errorf("%s: got %q, want %q (%v)", p, got[p], c, got)
		}
	}
	if _, ok := got["/httpRoutes/0/hosts/3"]; ok {
		t.Errorf("a tailnet name was refused: %v", got)
	}
}

// Version 1 configs (tsnet) lose the auth key and node settings.
func TestMigrate(t *testing.T) {
	x, _ := newExposure(&sdk.Env{InstanceID: "ts1", Logger: sdk.NewLogger(&strings.Builder{}, "error")})
	out, notes, err := x.plugin().Migrate(context.Background(), 1, json.RawMessage(`{"authKey":"tskey-auth-x","tailnetDomain":"t.ts.net","ephemeral":true}`))
	if err != nil || strings.Contains(string(out), "authKey") || !strings.Contains(string(out), "tailnetDomain") || len(notes) != 1 {
		t.Fatalf("%s %v %v", out, notes, err)
	}
}

// ---- Tailscale API (D126) ----

// fakeAPI is the slice of the Tailscale API n/ts uses, in memory.
type fakeAPI struct {
	mu       sync.Mutex
	key      string              // the accepted API access token
	client   [2]string           // the accepted OAuth client ID and secret
	svcs     map[string]service  // the tailnet's Services
	approved map[string]bool     // svc → this host approved
	auto     bool                // approve on definition, like autoApprovers
	rules    map[string][]string // autoApprovers.services; nil: the policy can't be read
	tokens   int                 // OAuth token exchanges
	calls    []string
	onPut    func(service)
}

func newAPI(t *testing.T) (*fakeAPI, string) {
	f := &fakeAPI{key: "tskey-api-good", client: [2]string{"cid", "tskey-client-good"}, svcs: map[string]service{}, approved: map[string]bool{}, auto: true}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, v any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	if r.URL.Path == "/api/v2/oauth/token" {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("client_id") != f.client[0] || r.Form.Get("client_secret") != f.client[1] {
			reply(401, map[string]string{"message": "invalid client secret " + r.Form.Get("client_secret")}) // echoes it: Kild must not
			return
		}
		f.tokens++
		reply(200, map[string]any{"access_token": "tok-123", "token_type": "Bearer", "expires_in": 3600})
		return
	}
	if a := r.Header.Get("Authorization"); a != "Bearer "+f.key && a != "Bearer tok-123" {
		reply(401, map[string]string{"message": "API token invalid: " + a}) // echoes it: Kild must not
		return
	}
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/v2/tailnet/-/")
	if !ok {
		reply(404, map[string]string{"message": "no such tailnet"})
		return
	}
	parts := strings.Split(rest, "/")
	switch {
	case rest == "acl":
		if f.rules == nil {
			reply(403, map[string]string{"message": "missing scope policy_file:read"})
			return
		}
		reply(200, map[string]any{"autoApprovers": map[string]any{"services": f.rules}})
	case rest == "services" && r.Method == http.MethodGet:
		out := []service{}
		for _, s := range f.svcs {
			out = append(out, s)
		}
		reply(200, map[string]any{"vipServices": out})
	case len(parts) == 2 && r.Method == http.MethodPut:
		var s service
		_ = json.NewDecoder(r.Body).Decode(&s)
		if s.Name != parts[1] {
			reply(400, map[string]string{"message": "name mismatch"})
			return
		}
		if f.onPut != nil {
			f.onPut(s)
		}
		s.Addrs = []string{"100.100.1.1", "fd7a::1"}
		f.svcs[s.Name] = s
		f.approved[s.Name] = f.approved[s.Name] || f.auto
		reply(200, s)
	case len(parts) == 2 && r.Method == http.MethodDelete:
		delete(f.svcs, parts[1])
		reply(200, struct{}{})
	case len(parts) == 5 && parts[2] == "device" && parts[4] == "approved":
		reply(200, map[string]bool{"approved": f.approved[parts[1]]})
	default:
		reply(404, map[string]string{"message": "not found"})
	}
}

func (f *fakeAPI) get(name string) (service, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.svcs[name]
	return s, ok
}

func apiCfg(cli, api, creds string, extra string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"cliPath":%q,"routerUrl":"http://127.0.0.1:80","statusMillis":100,"retrySeconds":5,"apiBase":%q,%s%s}`, cli, api, creds, extra))
}

// With an OAuth client, Kild exchanges it for a token, defines the Service
// before serving it, and deletes only its own definitions afterwards.
func TestServiceDefinedThroughAPI(t *testing.T) {
	f := tailscaletest.New(t, tailscaletest.Running())
	api, url := newAPI(t)
	api.svcs["svc:other"] = service{Name: "svc:other", Comment: "alice's", Ports: []string{"tcp:443"}}
	served := false
	api.onPut = func(service) { served = f.Get(t).Serve.Services["svc:app"] != nil }
	x := start(t, apiCfg(f.CLI, url, `"oauthClientId":"cid","oauthClientSecret":"tskey-client-good"`, ""))
	rt := apply(t, x, 1, "app."+tailnet)
	wait(t, "ready", func() bool { return x.Status(rt).State == ingressv1.RouteState_ROUTE_STATE_READY })
	s, ok := api.get("svc:app")
	if !ok || s.Comment != "managed by Kild (n/ts ts1)" || !slices.Equal(s.Ports, []string{"tcp:443"}) || !slices.Equal(s.Tags, []string{"tag:kild"}) {
		t.Fatalf("definition %+v %v", s, ok)
	}
	if served {
		t.Error("served before the Service was defined")
	}
	if f.Get(t).Serve.Services["svc:app"] == nil {
		t.Error("not served")
	}
	if api.tokens != 1 {
		t.Errorf("%d token exchanges, want 1 (cached)", api.tokens)
	}
	if es := x.ExposureStatus(); es.CertificatesWeek != 1 || len(es.GeneratedBases) != 1 || es.GeneratedBases[0] != tailnet {
		t.Errorf("exposure %+v", es)
	}

	apply(t, x, 2)
	wait(t, "deleted", func() bool { _, ok := api.get("svc:app"); return !ok })
	if _, ok := api.get("svc:other"); !ok {
		t.Error("a Service Kild didn't define was deleted")
	}
	if es := x.ExposureStatus(); es.CertificatesWeek != 1 {
		t.Errorf("the certificate stays counted for 7 days: %d", es.CertificatesWeek)
	}
}

// A Service someone else defined is never changed or served.
func TestForeignServiceConflict(t *testing.T) {
	f := tailscaletest.New(t, tailscaletest.Running())
	api, url := newAPI(t)
	api.svcs["svc:app"] = service{Name: "svc:app", Comment: "alice's", Ports: []string{"tcp:80"}}
	x := start(t, apiCfg(f.CLI, url, `"apiKey":"tskey-api-good"`, ""))
	rt := apply(t, x, 1, "app."+tailnet)
	wait(t, "conflict", func() bool { return strings.Contains(x.Status(rt).Message, "already exists") })
	if s, _ := api.get("svc:app"); s.Comment != "alice's" || !slices.Equal(s.Ports, []string{"tcp:80"}) {
		t.Errorf("modified: %+v", s)
	}
	if f.Get(t).Serve.Services["svc:app"] != nil {
		t.Error("served someone else's Service")
	}
	apply(t, x, 2)
	time.Sleep(300 * time.Millisecond)
	x.kick <- struct{}{}
	time.Sleep(300 * time.Millisecond)
	if _, ok := api.get("svc:app"); !ok {
		t.Error("deleted someone else's Service")
	}
}

// Not approved: the host error says where to approve it and gives the
// autoApprovers snippet; once approved it is ready.
func TestServiceApproval(t *testing.T) {
	f := tailscaletest.New(t, tailscaletest.Running())
	api, url := newAPI(t)
	api.auto = false
	api.rules = map[string][]string{}
	x := start(t, apiCfg(f.CLI, url, `"apiKey":"tskey-api-good"`, ""))
	rt := apply(t, x, 1, "app."+tailnet)
	wait(t, "unapproved", func() bool {
		return strings.Contains(x.Status(rt).Message, `"autoApprovers": {"services":{"tag:kild":["tag:kild"]}}`)
	})
	if !hasProblem(x.ExposureStatus(), "auto_approve") {
		t.Errorf("no auto_approve problem: %+v", x.ExposureStatus().Problems)
	}
	api.mu.Lock()
	api.approved["svc:app"] = true
	api.mu.Unlock()
	x.kick <- struct{}{}
	wait(t, "ready", func() bool { return x.Status(rt).State == ingressv1.RouteState_ROUTE_STATE_READY })
}

// The certificate budget: a warning at certificateWarn, new names refused at
// the limit with when the next slot frees, published names untouched.
func TestCertificateBudget(t *testing.T) {
	f := tailscaletest.New(t, tailscaletest.Running())
	x := start(t, json.RawMessage(fmt.Sprintf(`{"cliPath":%q,"routerUrl":"http://127.0.0.1:80","statusMillis":100,"retrySeconds":5,"certificatesPerWeek":3,"certificateWarn":2}`, f.CLI)))
	apply(t, x, 1, "a."+tailnet, "b."+tailnet)
	wait(t, "two", func() bool { return x.ExposureStatus().CertificatesWeek == 2 })
	if !hasProblem(x.ExposureStatus(), "certificates_low") {
		t.Errorf("no warning at 2 of 3: %+v", x.ExposureStatus().Problems)
	}
	apply(t, x, 2, "a."+tailnet, "b."+tailnet, "c."+tailnet)
	wait(t, "three", func() bool { return x.ExposureStatus().CertificatesWeek == 3 })
	rt := apply(t, x, 3, "a."+tailnet, "b."+tailnet, "c."+tailnet, "d."+tailnet)
	wait(t, "refused", func() bool {
		return strings.Contains(x.Status(rt).Message, "d."+tailnet+" is a new Tailscale Service name")
	})
	es := x.ExposureStatus()
	x.mu.Lock()
	oldest := slices.Min(slices.Collect(maps.Values(x.st.Certificates)))
	x.mu.Unlock()
	if es.NextCertificateMs != time.UnixMilli(oldest).Add(7*24*time.Hour).UnixMilli() || !hasProblem(es, "certificates_full") {
		t.Errorf("next %d, oldest %d, problems %+v", es.NextCertificateMs, oldest, es.Problems)
	}
	if !strings.Contains(x.Status(rt).Message, "once a slot frees up, at") {
		t.Errorf("no next-slot time: %s", x.Status(rt).Message)
	}
	if sv := f.Get(t).Serve.Services; sv["svc:c"] == nil || sv["svc:d"] != nil {
		t.Errorf("services %v", sv)
	}
}

// No secret reaches an error, a status or a log, whatever the API echoes.
func TestCredentialsNeverLeak(t *testing.T) {
	for _, creds := range []string{`"apiKey":"tskey-api-SECRET1234"`, `"oauthClientId":"cid","oauthClientSecret":"tskey-client-SECRET1234"`} {
		f := tailscaletest.New(t, tailscaletest.Running())
		_, url := newAPI(t)
		var log strings.Builder
		x, err := newExposure(&sdk.Env{InstanceID: "ts1", StateDir: t.TempDir(), Logger: sdk.NewLogger(&log, "debug")})
		if err != nil {
			t.Fatal(err)
		}
		p := x.plugin()
		raw := apiCfg(f.CLI, url, creds, "")
		if err := p.Configure(context.Background(), raw); err != nil {
			t.Fatal(err)
		}
		rt := apply(t, x, 1, "app."+tailnet)
		wait(t, "refused", func() bool { return strings.Contains(x.Status(rt).Message, "refused") })
		es, _ := json.Marshal(x.ExposureStatus())
		test, _ := json.Marshal(p.Test(context.Background(), raw))
		p.Close()
		for what, s := range map[string]string{"status": x.Status(rt).Message, "exposure": string(es), "test": string(test), "log": log.String()} {
			if strings.Contains(s, "SECRET1234") {
				t.Errorf("%s leaks the secret: %s", what, s)
			}
		}
	}
}

// Without credentials: today's manual path, and the instructions for it.
func TestNoCredentials(t *testing.T) {
	f := tailscaletest.New(t, tailscaletest.Running())
	x := start(t, cfg(f.CLI, "http://127.0.0.1:80", false))
	rt := apply(t, x, 1, "app."+tailnet)
	wait(t, "ready", func() bool { return x.Status(rt).State == ingressv1.RouteState_ROUTE_STATE_READY })
	var p *ingressv1.Problem
	for _, q := range x.ExposureStatus().Problems {
		if q.Code == "manual_services" {
			p = q
		}
	}
	if p == nil || p.Severity != "warning" || !strings.Contains(p.Fix, "Trust credentials") || !strings.Contains(p.Fix, "admin console › Services") {
		t.Fatalf("manual problem %+v", p)
	}
	res := x.plugin().Test(context.Background(), cfg(f.CLI, "http://127.0.0.1:80", false))
	var ids []string
	for _, s := range res.Steps {
		ids = append(ids, s.Id+"="+s.State)
	}
	want := []string{"tailscaled=ok", "https=ok", "tagged=ok", "credentials=warn", "auto_approve=skipped", "certificates=ok"}
	if !slices.Equal(ids, want) || !res.Ok {
		t.Errorf("steps %v ok=%v, want %v", ids, res.Ok, want)
	}
}

// The Test hook with working credentials and an autoApprovers rule.
func TestTestHook(t *testing.T) {
	f := tailscaletest.New(t, tailscaletest.Running())
	api, url := newAPI(t)
	api.rules = map[string][]string{"tag:kild": {"tag:kild"}}
	x := start(t, cfg(f.CLI, "http://127.0.0.1:80", false))
	res := x.plugin().Test(context.Background(), apiCfg(f.CLI, url, `"apiKey":"tskey-api-good"`, ""))
	for _, s := range res.Steps {
		if s.State != "ok" {
			t.Errorf("%s: %s %s", s.Id, s.State, s.Message)
		}
	}
	if !res.Ok || len(res.Steps) != 6 || len(api.calls) != 2 {
		t.Errorf("ok=%v steps=%d calls=%v", res.Ok, len(res.Steps), api.calls)
	}
	f.Edit(t, func(s *tailscaletest.State) { s.Status.Self.Tags = nil })
	if res := x.plugin().Test(context.Background(), cfg(f.CLI, "", false)); res.Ok || res.Steps[2].Id != "tagged" || res.Steps[2].Command == "" {
		t.Errorf("untagged: %+v", res)
	}
}

// Version 2 configs need no change: the new settings default from zero values.
func TestMigrateV2(t *testing.T) {
	x, _ := newExposure(&sdk.Env{InstanceID: "ts1", Logger: sdk.NewLogger(&strings.Builder{}, "error")})
	p := x.plugin()
	in := `{"funnel":true,"tailnetDomain":"t.ts.net"}`
	out, notes, err := p.Migrate(context.Background(), 2, json.RawMessage(in))
	if err != nil || len(notes) != 0 || p.Info.ConfigVersion != 3 {
		t.Fatalf("%s %v %v", out, notes, err)
	}
	var c Config
	_ = json.Unmarshal(out, &c)
	if l, w := c.limits(); l != 50 || w != 40 || !c.deleteServices() || !slices.Equal(c.serviceTags(), []string{"tag:kild"}) || c.newAPI() != nil {
		t.Errorf("defaults %d %d %v %v", l, w, c.deleteServices(), c.serviceTags())
	}
}

func hasProblem(es *ingressv1.ExposureStatus, code string) bool {
	return slices.ContainsFunc(es.Problems, func(p *ingressv1.Problem) bool { return p.Code == code })
}
