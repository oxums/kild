package waf

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router/gate"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func newSvc(t *testing.T) (*Service, *config.Resolver) {
	t.Helper()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	return New(cfg, func(context.Context, string) string { return "ws1" }), cfg
}

func service(id string, p *WAFPolicy) *domain.Resource {
	spec := map[string]any{"config": map[string]any{}}
	if p != nil {
		spec["config"] = map[string]any{"waf": p}
	}
	b, _ := json.Marshal(spec)
	return &domain.Resource{Kind: domain.KindService, Name: id, Spec: b}
}

func on() *bool { b := true; return &b }

func meta(rid string) deploy.RouteMeta {
	return deploy.RouteMeta{ProjectID: "p1", EnvironmentID: "e1", ResourceID: rid}
}

// No WAF on hosts without it: a service that does not turn it on (and the
// setting off) gets no check; a non-service never does.
func TestNoWAFWithout(t *testing.T) {
	s, cfg := newSvc(t)
	ctx := context.Background()
	if raw := s.RouteCheck(ctx, &ingressv1.HttpRoute{Id: "r1", ResourceId: "a"}, meta("a"), service("a", nil)); raw != nil {
		t.Fatalf("off by default: %s", raw)
	}
	raw := s.RouteCheck(ctx, &ingressv1.HttpRoute{Id: "r1", ResourceId: "a"}, meta("a"), service("a", &WAFPolicy{Enabled: on(), Exclusions: []gate.WAFExclusion{{Rules: []int{942100}, Path: "/x"}}}))
	var w gate.WAFConfig
	if json.Unmarshal(raw, &w) != nil || w.Mode != gate.WAFDetect || w.Paranoia != 1 || w.Threshold != 5 || w.InspectBytes != 128<<10 || len(w.Exclusions) != 1 || !strings.Contains(w.Methods, "DELETE") {
		t.Fatalf("detect only by default, with the settings: %s", raw)
	}
	// The project turns it on for every service; one service turns it off.
	if err := cfg.Set(config.Ref{Scope: config.ScopeProject, ID: "p1"}, SetEnabled.Key, true, "t"); err != nil {
		t.Fatal(err)
	}
	if s.RouteCheck(ctx, &ingressv1.HttpRoute{Id: "r2", ResourceId: "b"}, meta("b"), service("b", nil)) == nil {
		t.Fatal("the project setting applies")
	}
	off := false
	if s.RouteCheck(ctx, &ingressv1.HttpRoute{Id: "r3", ResourceId: "c"}, meta("c"), service("c", &WAFPolicy{Enabled: &off})) != nil {
		t.Fatal("the service's own choice wins")
	}
	db := service("d", &WAFPolicy{Enabled: on()})
	db.Kind = domain.KindDatabase
	if s.RouteCheck(ctx, &ingressv1.HttpRoute{Id: "r4", ResourceId: "d"}, meta("d"), db) != nil {
		t.Fatal("only services")
	}
	if err := cfg.Set(config.Ref{Scope: config.ScopeProject, ID: "p1"}, Flag.Key, false, "t"); err != nil {
		t.Fatal(err)
	}
	if s.RouteCheck(ctx, &ingressv1.HttpRoute{Id: "r2", ResourceId: "b"}, meta("b"), service("b", nil)) != nil {
		t.Fatal("flags.waf off: left out of route tables")
	}
}

// Edge case 7: more distinct rule sets than waf.engines.max is refused at
// stage, with the number; one more route on a rule set already running is not.
func TestEngineCap(t *testing.T) {
	s, cfg := newSvc(t)
	ctx := context.Background()
	if err := cfg.Set(config.Instance[0], SetMaxEngines.Key, 2, "t"); err != nil {
		t.Fatal(err)
	}
	for i, th := range []int{5, 9} {
		rid := string(rune('a' + i))
		s.RouteCheck(ctx, &ingressv1.HttpRoute{Id: "r" + rid, ResourceId: rid}, meta(rid), service(rid, &WAFPolicy{Enabled: on(), Threshold: th}))
	}
	errs := s.CheckStage(ctx, "z", "p1", "e1", WAFPolicy{Enabled: on(), Threshold: 12}, nil)
	if len(errs) != 1 || !strings.Contains(errs[0], "already run 2 distinct rule sets") || !strings.Contains(errs[0], "waf.engines.max = 2") {
		t.Fatalf("over the cap: %v", errs)
	}
	if errs := s.CheckStage(ctx, "z", "p1", "e1", WAFPolicy{Enabled: on(), Threshold: 9, Mode: gate.WAFBlock}, nil); len(errs) != 0 {
		t.Fatalf("a rule set already running: %v", errs)
	}
	if errs := s.CheckStage(ctx, "a", "p1", "e1", WAFPolicy{Enabled: on(), Threshold: 12}, nil); len(errs) != 0 {
		t.Fatalf("a service moving off its own rule set: %v", errs)
	}
	off := false
	if errs := s.CheckStage(ctx, "z", "p1", "e1", WAFPolicy{Enabled: &off, Threshold: 12}, []string{"nginx"}); len(errs) != 0 {
		t.Fatalf("a firewall that is off needs nothing: %v", errs)
	}
}
