package deploy_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// TestBuildingRoutes: a first deploy gets its HTTP route (without endpoints)
// while it builds, so the router can serve the building page; the route sync
// follows the deployment's state by itself (no resync tick needed), and once
// it serves, the route has endpoints and nothing is pending. Not parallel: it
// sets the DecorateRoutes seam.
func TestBuildingRoutes(t *testing.T) {
	var mu sync.Mutex
	metas := map[string]deploy.RouteMeta{}
	prev := deploy.DecorateRoutes
	deploy.DecorateRoutes = func(_ context.Context, _ map[string]*ingressv1.RouteSnapshot, meta map[string]deploy.RouteMeta, _ map[string][]*ingressv1.Endpoint) {
		mu.Lock()
		defer mu.Unlock()
		for k, v := range meta {
			metas[k] = v
		}
	}
	t.Cleanup(func() { deploy.DecorateRoutes = prev })

	w := newWorld(t)
	release := make(chan struct{})
	w.boot(func(ctx context.Context, step, _ string) error {
		if step == string(domain.DeployBuilding) {
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	// The fake router starts in the background: wait until it answers, so the
	// table that follows comes from the deployment's own state changes.
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		in, err := w.spy.HostComponents.Ingress(w.inst["n"])
		if err == nil {
			if _, err = in.GetStatus(w.ctx, connect.NewRequest(&ingressv1.GetStatusRequest{})); err == nil {
				break
			}
		}
		if time.Now().After(end) {
			t.Fatalf("the router never started: %v", err)
		}
	}
	d := w.deploy("v1")
	w.waitState(d.ID, domain.DeployBuilding, 10*time.Second)

	// The applied table (not a recomputed one) holds the route: the state change resynced it.
	route := func() *ingressv1.HttpRoute {
		w.spy.mu.Lock()
		defer w.spy.mu.Unlock()
		for _, r := range w.spy.table.GetHttpRoutes() {
			if slices.Contains(r.Hosts, host) {
				return r
			}
		}
		return nil
	}
	for end := time.Now().Add(5 * time.Second); route() == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			tables, err := w.engine().RouteTables(w.ctx)
			t.Fatalf("no route for the building service: the router would answer 404 instead of the building page (computed now: %v %v)", tables, err)
		}
	}
	if r := route(); len(r.Endpoints) != 0 || r.ResourceId != w.resID {
		t.Fatalf("building route %v, want no endpoints", r)
	}
	tables, err := w.engine().RouteTables(w.ctx)
	must(t, err)
	if l4 := tables[w.inst["n"]].GetL4Routes(); len(l4) != 0 {
		t.Fatalf("L4 routes for a deployment on its way: %v", l4)
	}
	mu.Lock()
	pending := metas[w.resID].Pending
	mu.Unlock()
	if pending != domain.DeployBuilding {
		t.Fatalf("pending %q, want building", pending)
	}

	close(release)
	w.waitState(d.ID, domain.DeployActive, 15*time.Second)
	_, err = w.engine().RouteTables(w.ctx)
	must(t, err)
	mu.Lock()
	pending = metas[w.resID].Pending
	mu.Unlock()
	if pending != "" {
		t.Fatalf("pending %q once it serves, want none", pending)
	}
	for end := time.Now().Add(5 * time.Second); len(w.spy.endpoints()) != 2; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("endpoints %v once it serves, want 2", w.spy.endpoints())
		}
	}
}

// TestFailedRoutes: a first deploy that fails leaves its domains routed
// (no endpoints, Failed in the route meta) for the deploy failed page,
// instead of the router's "nothing is published here".
func TestFailedRoutes(t *testing.T) {
	var mu sync.Mutex
	metas := map[string]deploy.RouteMeta{}
	prev := deploy.DecorateRoutes
	deploy.DecorateRoutes = func(_ context.Context, _ map[string]*ingressv1.RouteSnapshot, meta map[string]deploy.RouteMeta, _ map[string][]*ingressv1.Endpoint) {
		mu.Lock()
		defer mu.Unlock()
		for k, v := range meta {
			metas[k] = v
		}
	}
	t.Cleanup(func() { deploy.DecorateRoutes = prev })

	w := newWorld(t)
	w.boot(nil)
	w.setSpec(`{"source":{"repo":"github.com/acme/web","branch":"main"},"config":{"simulateBuildFailure":true,"domains":[{"host":"` + host + `","port":8080},{"kind":"tcp","host":"tcp.test","port":5432,"publicPort":15432}]}}`)
	d := w.deploy("v1")
	w.waitState(d.ID, domain.DeployFailed, 15*time.Second)
	tables, err := w.engine().RouteTables(w.ctx)
	must(t, err)
	tb := tables[w.inst["n"]]
	if len(tb.GetHttpRoutes()) != 1 || len(tb.HttpRoutes[0].Endpoints) != 0 || !slices.Contains(tb.HttpRoutes[0].Hosts, host) || len(tb.GetL4Routes()) != 0 {
		t.Fatalf("after a failed first deploy: http %v l4 %v, want one route without endpoints and no TCP port", tb.GetHttpRoutes(), tb.GetL4Routes())
	}
	mu.Lock()
	m := metas[w.resID]
	mu.Unlock()
	if !m.Failed || m.Pending != "" {
		t.Fatalf("meta %+v, want Failed", m)
	}
}
