package waf

import (
	"context"
	"encoding/json"
	"slices"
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

// Edge case 3: an exclusion naming a rule id that does not exist is refused
// at stage, with what, why and the fix.
func TestUnknownRuleId(t *testing.T) {
	errs := WAFPolicy{Exclusions: []gate.WAFExclusion{{Rules: []int{942999}, Path: "/search"}}}.Validate(100)
	if len(errs) != 1 || !strings.Contains(errs[0], "942999 is not a detection rule") || !strings.Contains(errs[0], "kild waf rules") || !strings.Contains(errs[0], "exclusions.0.rules") {
		t.Fatalf("%v", errs)
	}
	errs = WAFPolicy{Exclusions: []gate.WAFExclusion{{Rules: []int{949110}}}}.Validate(100)
	if len(errs) != 1 || !strings.Contains(errs[0], "set mode to detect") {
		t.Fatalf("the blocking rule: %v", errs)
	}
	if errs := (WAFPolicy{Exclusions: []gate.WAFExclusion{{Rules: []int{942100, 941100}, Path: "/api/*"}, {Rules: []int{920350}}}}).Validate(100); len(errs) != 0 {
		t.Fatalf("known rules: %v", errs)
	}
	errs = WAFPolicy{Mode: "log", Paranoia: 5, Threshold: -1, Exclusions: []gate.WAFExclusion{{Path: "search?q=1"}}}.Validate(100)
	if len(errs) != 5 {
		t.Fatalf("each field is named: %v", errs)
	}
	many := make([]gate.WAFExclusion, 3)
	for i := range many {
		many[i] = gate.WAFExclusion{Rules: []int{942100}}
	}
	if errs := (WAFPolicy{Exclusions: many}).Validate(2); len(errs) != 1 || !strings.Contains(errs[0], "waf.exclusions.max") {
		t.Fatalf("limit: %v", errs)
	}
}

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

// Routers that cannot run the firewall refuse it at stage, naming the router to use.
func TestRouterWithoutWAF(t *testing.T) {
	s, _ := newSvc(t)
	errs := s.CheckStage(context.Background(), "a", "p1", "e1", WAFPolicy{Enabled: on()}, []string{"nginx-1"})
	if len(errs) != 1 || !strings.Contains(errs[0], "nginx-1") || !strings.Contains(errs[0], "n/caddy") {
		t.Fatalf("%v", errs)
	}
}

// "Add exclusion for this rule on this path": merged into the path's exclusion.
func TestAddExclusion(t *testing.T) {
	p := AddExclusion(WAFPolicy{}, "/search", 942100)
	p = AddExclusion(p, "/search", 942100, 942190)
	p = AddExclusion(p, "", 920350)
	if len(p.Exclusions) != 2 || !slices.Equal(p.Exclusions[0].Rules, []int{942100, 942190}) || p.Exclusions[1].Path != "" {
		t.Fatalf("%+v", p.Exclusions)
	}
	orig := WAFPolicy{Exclusions: []gate.WAFExclusion{{Rules: []int{1}, Path: "/a"}}}
	_ = AddExclusion(orig, "/a", 2)
	if len(orig.Exclusions[0].Rules) != 1 {
		t.Fatal("the original is not changed")
	}
}

func TestDocsURL(t *testing.T) {
	s, _ := newSvc(t)
	for _, r := range s.Rules() {
		if r.ID == 942100 {
			if !strings.HasPrefix(r.Docs, "https://github.com/coreruleset/coreruleset/blob/v4.") || !strings.Contains(r.Docs, "REQUEST-942-APPLICATION-ATTACK-SQLI.conf#L") {
				t.Fatal(r.Docs)
			}
			return
		}
	}
	t.Fatal("942100 is listed")
}
