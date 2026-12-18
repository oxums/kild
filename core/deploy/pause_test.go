package deploy_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// routeOf is the HTTP route of the test host across every router's table (nil: none).
func (w *world) routeOf() *ingressv1.HttpRoute {
	w.t.Helper()
	tables, err := w.engine().RouteTables(w.ctx)
	must(w.t, err)
	for _, tb := range tables {
		for _, rt := range tb.HttpRoutes {
			if slices.Contains(rt.Hosts, host) {
				return rt
			}
		}
	}
	return nil
}

// TestPauseAndResume (D128): pausing stops the replicas and keeps the route
// with no endpoints (the Paused page); a new deploy while paused builds but
// stays paused and replaces the old paused one; the pause survives a
// restart; resume serves again, through the normal health check.
func TestPauseAndResume(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)

	d, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", func(store.Tx, *domain.Deployment) error { return nil })
	must(t, err)
	if d.State != domain.DeployPaused || d.Message != "Paused by Ada" {
		t.Fatalf("paused: %s %q", d.State, d.Message)
	}
	if n := len(w.workloads(v1.ID)); n != 0 {
		t.Errorf("%d workloads left running while paused", n)
	}
	if rt := w.routeOf(); rt == nil || len(rt.Endpoints) != 0 {
		t.Errorf("paused route %v: want the host kept with no endpoints", rt)
	}
	if _, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil); !errors.Is(err, store.ErrConflict) {
		t.Errorf("pausing twice: %v, want a conflict", err)
	}

	v2 := w.waitState(w.deploy("v2").ID, domain.DeployPaused, 15*time.Second)
	if v2.Message != deploy.MsgPausedNew {
		t.Errorf("new deploy while paused: %q", v2.Message)
	}
	w.waitState(v1.ID, domain.DeployRemoved, 10*time.Second)
	if n := len(w.workloads(v2.ID)); n != 0 {
		t.Errorf("the deployment made while paused started %d workloads", n)
	}

	w.kill()
	w.boot(nil)
	time.Sleep(300 * time.Millisecond) // a few supervise passes
	if d, err := w.st.GetDeployment(w.ctx, v2.ID); err != nil || d.State != domain.DeployPaused || len(w.workloads(v2.ID)) != 0 {
		t.Fatalf("after a restart: %v %v, %d workloads; want still paused with none", d.State, err, len(w.workloads(v2.ID)))
	}

	d, err = w.engine().ResumeResource(w.ctx, w.env.ID, w.resID, nil)
	must(t, err)
	if d.ID != v2.ID || d.State != domain.DeployActive {
		t.Fatalf("resumed: %s %s, want %s active", d.ID, d.State, v2.ID)
	}
	w.converged(d)
	if _, err := w.engine().ResumeResource(w.ctx, w.env.ID, w.resID, nil); !errors.Is(err, store.ErrConflict) {
		t.Errorf("resuming a running service: %v, want a conflict", err)
	}
}
