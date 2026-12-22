package sandbox_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/sandbox"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

var configInstance = config.Ref{Scope: config.ScopeInstance}

// routes is the fake routers' side: what a sync would send router "n1".
type routes struct {
	syncs, resyncs int
	errs           map[int]string
	taken          map[string]bool
}

func (w *world) routing(r *routes) {
	w.m.UseRouting(sandbox.Routing{
		Router: func(context.Context, sandbox.Env) (string, error) { return "n1", nil },
		Sync:   func(context.Context, string) (map[int]string, error) { r.syncs++; return r.errs, nil },
		Resync: func() { r.resyncs++ },
		Taken:  func(_ context.Context, h string) (bool, error) { return r.taken[h], nil },
		Publish: func(_ context.Context, _ sandbox.Env, via string) (string, string, error) {
			switch via {
			case "", "router":
				return "router", "kild.localhost", nil
			case "cf":
				return "cf", "apps.example.com", nil
			}
			return "", "", &sandbox.Problem{Status: 409, Code: "publish_unavailable", Title: "Can't publish the port there", Detail: via + " has no wildcard"}
		},
		Offline: func(_ context.Context, _ sandbox.Env, name string, cut bool) *ingressv1.RoutePages {
			if cut {
				name += " (out of reach)"
			}
			return &ingressv1.RoutePages{DeployingHtml: "Offline " + name, RetryAfterSeconds: 5}
		},
	})
}

func table(m *sandbox.Manager, ctx context.Context) []*ingressv1.HttpRoute {
	t := map[string]*ingressv1.RouteSnapshot{"n1": {HttpRoutes: []*ingressv1.HttpRoute{{Id: "res_1:80", Hosts: []string{"shop.example.com"}}}}}
	m.AddRoutes(ctx, t)
	return t["n1"].HttpRoutes[1:]
}

// TestExposedPorts: expose (instant, private by default), the route the
// routers get, pause drops it, resume brings it back, a restarted server
// routes it again from the record alone, unexpose and delete remove it.
func TestExposedPorts(t *testing.T) {
	w := newWorld(t)
	ctx := w.ctx
	r := &routes{taken: map[string]bool{"shop.example.com": true}}
	w.routing(r)

	sb, err := w.m.Create(ctx, w.env, "usr_test", sandbox.SandboxCreate{Name: "web"}, true)
	must(t, err)
	if sb.State != sandbox.StateRunning {
		t.Fatalf("it did not start, so Expose would only say \"no network\": %s: %s", sb.State, sb.Message)
	}
	p, l, err := w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 3000})
	must(t, err)
	wantHost := "3000-" + strings.ReplaceAll(sb.ID, "_", "-") + ".kild.localhost"
	if p.Host != wantHost || p.URL != "https://"+wantHost || p.Public || p.State != sandbox.PortReady || p.Router != "n1" || r.syncs != 1 {
		t.Fatalf("exposed: %+v (syncs %d)", p, r.syncs)
	}
	if !router.ValidBypassSecret(l.AccessToken) || l.Max != 10 || len(l.Items) != 1 {
		t.Fatalf("list: %+v", l)
	}
	got, err := w.m.Get(ctx, sb.ID)
	must(t, err)
	if len(got.Ports) != 1 || got.Ports[0].State != sandbox.PortReady {
		t.Fatalf("the sandbox view carries its ports: %+v", got.Ports)
	}

	rt := table(w.m, ctx)
	if len(rt) != 1 || rt[0].Id != sb.ID+":3000" || rt[0].Hosts[0] != wantHost || len(rt[0].Endpoints) != 1 || !strings.HasSuffix(rt[0].Endpoints[0].Address, ":3000") || !rt[0].Websockets {
		t.Fatalf("route: %+v", rt)
	}
	rules, err := router.Parse([]byte(rt[0].RulesJson))
	must(t, err)
	if err := router.Validate(rules, router.Limits{}, router.Caps{}, nil); err != nil || len(rules) != 2 || !strings.Contains(rt[0].RulesJson, l.AccessToken) {
		t.Fatalf("private rules: %v %s", err, rt[0].RulesJson)
	}

	// Public, with a custom domain; a domain a service routes is refused.
	pub := true
	p, _, err = w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 8080, Domain: "App.Example.org.", Public: &pub})
	must(t, err)
	if p.Domain != "app.example.org" || !p.Public {
		t.Fatalf("public with domain: %+v", p)
	}
	var pe *sandbox.Problem
	if _, _, err := w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 9000, Domain: "shop.example.com"}); !errors.As(err, &pe) || pe.Code != "domain_taken" {
		t.Fatalf("taken domain: %v", err)
	}
	if _, _, err := w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 9000, Domain: "http://x/y"}); !errors.As(err, &pe) || pe.Status != 422 {
		t.Fatalf("bad domain: %v", err)
	}
	rt = table(w.m, ctx)
	if len(rt) != 2 || rt[1].RulesJson != "" || len(rt[1].Hosts) != 2 || rt[1].Hosts[1] != "app.example.org" || rt[1].DnsTarget != rt[1].Hosts[0] {
		t.Fatalf("public route: %+v", rt)
	}

	// A router error shows on the port, with the router's words.
	r.errs = map[int]string{3000: "certificate: rate limited"}
	p, _, err = w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 3000})
	must(t, err)
	if p.State != sandbox.PortError || p.Message != "certificate: rate limited" {
		t.Fatalf("router error: %+v", p)
	}
	r.errs = nil

	// Pause: the routes stay with no endpoints and the Offline page (D126; the
	// routers are told at once); resume: the endpoints are back.
	before := r.resyncs
	_, err = w.m.Pause(ctx, sb.ID)
	must(t, err)
	if rt := table(w.m, ctx); len(rt) != 2 || len(rt[0].Endpoints) != 0 || rt[0].GetPages().GetDeployingHtml() != "Offline web" || rt[0].RulesJson == "" || r.resyncs == before {
		t.Fatalf("paused: routes %+v, resyncs %d→%d", rt, before, r.resyncs)
	}
	if got, _ := w.m.Get(ctx, sb.ID); got.Ports[0].State != sandbox.PortPaused {
		t.Fatalf("paused port: %+v", got.Ports[0])
	}
	_, err = w.m.Resume(ctx, sb.ID, 0)
	must(t, err)
	if rt := table(w.m, ctx); len(rt) != 2 || len(rt[0].Endpoints) != 1 || rt[0].Pages != nil {
		t.Fatalf("resumed: %+v", rt)
	}

	// A restarted server: a new manager on the same records routes the same.
	m2 := sandbox.New(sandbox.Options{Store: w.st, Config: w.cfg, Components: w.c, Logger: slog.New(slog.DiscardHandler)})
	if rt := table(m2, ctx); len(rt) != 2 {
		t.Fatalf("after a restart: %d routes", len(rt))
	}

	l, err = w.m.Unexpose(ctx, sb.ID, 8080)
	must(t, err)
	if len(l.Items) != 1 || len(table(w.m, ctx)) != 1 {
		t.Fatalf("unexposed: %+v", l.Items)
	}
	if _, err := w.m.Unexpose(ctx, sb.ID, 8080); !errors.As(err, &pe) || pe.Status != 404 {
		t.Fatalf("unexpose twice: %v", err)
	}
	must(t, w.m.Delete(ctx, sb.ID))
	if rt := table(w.m, ctx); len(rt) != 0 {
		t.Fatalf("deleted: %d routes", len(rt))
	}
}

func TestExposeRefusals(t *testing.T) {
	w := newWorld(t)
	ctx := w.ctx
	w.routing(&routes{})
	var pe *sandbox.Problem

	none, err := w.m.Create(ctx, w.env, "usr_test", sandbox.SandboxCreate{Network: sandbox.NetNone}, true)
	must(t, err)
	if _, _, err := w.m.Expose(ctx, none.ID, "usr_test", sandbox.PortExpose{Port: 80}); !errors.As(err, &pe) || pe.Code != "no_network" {
		t.Fatalf("network none: %v", err)
	}
	sb, err := w.m.Create(ctx, w.env, "usr_test", sandbox.SandboxCreate{}, true)
	must(t, err)
	if _, _, err := w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 70000}); !errors.As(err, &pe) || pe.Status != 422 {
		t.Fatalf("bad port: %v", err)
	}
	must(t, w.cfg.Set(configInstance, "sandbox.ports.max_per_sandbox", 1, ""))
	_, _, err = w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 80})
	must(t, err)
	if _, _, err := w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 81}); !errors.As(err, &pe) || pe.Code != "limit" {
		t.Fatalf("limit: %v", err)
	}
	if _, _, err := w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 80}); err != nil {
		t.Fatalf("exposing an exposed port again is a change, not one more: %v", err)
	}
	// D126: a port published through Cloudflare gets a name under the wildcard; a publisher that can't make names is refused.
	p, _, err := w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 80, Via: "cf"})
	must(t, err)
	if p.Via != "cf" || !strings.HasSuffix(p.Host, ".apps.example.com") || p.URL != "https://"+p.Host {
		t.Fatalf("via cf: %+v", p)
	}
	if _, _, err := w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 80, Via: "nocf"}); !errors.As(err, &pe) || pe.Code != "publish_unavailable" {
		t.Fatalf("via without a wildcard: %v", err)
	}
	must(t, w.cfg.Set(configInstance, "sandbox.ports.host_pattern", "{port}_{sandbox}", ""))
	must(t, w.cfg.Set(configInstance, "sandbox.ports.max_per_sandbox", 5, ""))
	if _, _, err := w.m.Expose(ctx, sb.ID, "usr_test", sandbox.PortExpose{Port: 82}); !errors.As(err, &pe) || pe.Code != "invalid_pattern" {
		t.Fatalf("bad pattern: %v", err)
	}
}
