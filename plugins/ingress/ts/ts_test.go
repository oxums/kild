package ts

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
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
	if got := tailscale.Root(st.Serve.Web, self+":443"); got != "proxy "+router {
		t.Errorf("machine name serves %q", got)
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
