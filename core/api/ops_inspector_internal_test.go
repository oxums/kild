package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/inspector"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// TestManagedRuleLifecycle (D210 edge case 15): a service with capture rules
// gets managed route rules to the recording listener, its own endpoints behind
// it as draining backups; removing the rules (or the flag) removes the rules,
// the target and the listener.
func TestManagedRuleLifecycle(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.sleep.activator_bind", "127.0.0.1", ""); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &Server{cfg: cfg, log: log, insp: inspector.New(inspector.Options{Config: cfg, Log: log})}
	t.Cleanup(func() { s.insp.Drop("rt_web") })
	rt := &ingressv1.HttpRoute{Id: "rt_web", ResourceId: "res_web", Endpoints: []*ingressv1.Endpoint{
		{Address: "10.0.0.5:8080", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}}
	m := deploy.RouteMeta{ProjectID: "prj_a", EnvironmentID: "env_a", ResourceID: "res_web", Name: "web"}
	res := func(capture string) *domain.Resource {
		spec, _ := json.Marshal(map[string]any{"config": map[string]any{"capture": json.RawMessage(capture)}})
		return &domain.Resource{Kind: domain.KindService, Name: "web", Spec: spec}
	}

	rules, target := s.captureRoute(context.Background(), rt, m, res(`[{"path":"/stripe"},{"path":"/hooks/*"}]`))
	if len(rules) != 2 || rules[0].Then.Service != inspector.CaptureTarget || target == nil || len(target.Endpoints) != 2 {
		t.Fatalf("rules %+v target %+v", rules, target)
	}
	lis := s.insp.Listening("rt_web")
	if lis == "" || target.Endpoints[0].Address != lis || target.Endpoints[0].State != ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE ||
		target.Endpoints[1].Address != "10.0.0.5:8080" || target.Endpoints[1].State != ingressv1.EndpointState_ENDPOINT_STATE_DRAINING {
		t.Fatalf("target %+v listening %q", target.Endpoints, lis)
	}
	// A new deployment: same listener, new endpoints behind it.
	rt.Endpoints[0].Address = "10.0.0.6:8080"
	if _, target = s.captureRoute(context.Background(), rt, m, res(`[{"path":"/stripe"}]`)); target.Endpoints[0].Address != lis || target.Endpoints[1].Address != "10.0.0.6:8080" {
		t.Fatalf("after a deploy %+v", target.Endpoints)
	}
	// The rules are removed.
	if rules, target = s.captureRoute(context.Background(), rt, m, res(`[]`)); rules != nil || target != nil || s.insp.Listening("rt_web") != "" {
		t.Fatalf("after removal: %+v %+v %q", rules, target, s.insp.Listening("rt_web"))
	}
	// The flag is off for the project.
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "flags.inspector", false, "")
	if rules, _ = s.captureRoute(context.Background(), rt, m, res(`[{"path":"/stripe"}]`)); rules != nil || s.insp.Listening("rt_web") != "" {
		t.Fatal("rules with the flag off")
	}
}
