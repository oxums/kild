package api

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/templates"
)

func TestVarFieldsSplitsWholeMap(t *testing.T) {
	base := map[string]any{"name": "a"}
	draft := map[string]any{"name": "a", "variables": map[string]any{"A/B": map[string]any{"value": "1"}, "C": map[string]any{"value": "2"}}}
	got := varFields([]domain.FieldChange{{Path: "/name"}, {Path: "/variables"}}, base, draft)
	want := []string{"/name", "/variables/A~1B", "/variables/C"}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i, f := range got {
		if f.Path != want[i] {
			t.Errorf("field %d: %q, want %q", i, f.Path, want[i])
		}
	}
	if ui, _ := uiPathOf(got[1].Path); ui != "variables.A/B" {
		t.Errorf("ui path %q", ui)
	}
}

func TestCheckConfig(t *testing.T) {
	for _, bad := range []map[string]any{{"healthcheckPath": "health"}, {"cpuLimit": 0.1}, {"cpuLimit": 64}, {"restartPolicy": "sometimes"},
		{"domains": []any{map[string]any{"kind": "custom", "host": "a.example.com", "targetPort": 70000.0}}},
		{"domains": []any{map[string]any{"kind": "tcp", "host": "tcp.example.com", "port": 5432.0, "targetPort": 5432.0}}}} {
		if err := checkConfig(domain.KindService, bad); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
	if err := checkConfig(domain.KindService, map[string]any{"healthcheckPath": "/health", "cpuLimit": 1.5, "restartPolicy": nil,
		"domains": []any{map[string]any{"kind": "generated", "host": "a.example.com"}, map[string]any{"kind": "custom", "host": "b.example.com", "targetPort": 9001.0}, map[string]any{"kind": "custom", "host": "c.example.com", "targetPort": 0.0}}}); err != nil {
		t.Errorf("valid config refused: %v", err)
	}
	// D75: several generated domains, on one port or not, but each host once.
	gen := func(host string, port float64) map[string]any {
		return map[string]any{"kind": "generated", "host": host, "targetPort": port}
	}
	if err := checkConfig(domain.KindService, map[string]any{"domains": []any{gen("a.example.com", 0), gen("b.example.com", 0), gen("c.example.com", 9001),
		map[string]any{"kind": "custom", "host": "d.example.com"}, map[string]any{"kind": "tcp", "host": "tcp.example.com", "port": 5432.0}, map[string]any{"kind": "tcp", "host": "tcp.example.com", "port": 6379.0}}}); err != nil {
		t.Errorf("several generated domains refused: %v", err)
	}
	if err := checkConfig(domain.KindService, map[string]any{"domains": []any{gen("a.example.com", 0), map[string]any{"kind": "custom", "host": "A.example.com", "targetPort": 9001.0}}}); err == nil {
		t.Error("a host listed twice was accepted")
	}
}

// A refused value reads as a sentence, with the field's path and value kept for programs.
func TestConfigErrorIsPlain(t *testing.T) {
	for _, c := range []struct {
		cfg  map[string]any
		want string
	}{
		{map[string]any{"cpuLimit": 0.05}, "CPU limit is 0.05 vCPU. It goes from 0.25 to 32 in steps of 0.25."},
		{map[string]any{"memoryLimit": 1 << 20}, "Memory limit is 1 MiB. It goes from 64 MiB to 16 GiB."},
		{map[string]any{"healthcheckTimeout": 0}, "Health check timeout is 0 s. It goes from 1 to 3600."},
		{map[string]any{"replicas": "two"}, `Replicas is "two". It must be a whole number.`},
		{map[string]any{"healthcheckPath": "health"}, `Health check path is "health". It must look like "/health".`},
		{map[string]any{"domains": []any{map[string]any{"kind": "custom", "host": "a.example.com", "targetPort": 70000.0}}}, "domains.0.targetPort is 70000. It goes from 0 to 65535."},
	} {
		err := checkConfig(domain.KindService, c.cfg)
		if err == nil || err.Error() != c.want+" Change the value and stage it again." {
			t.Errorf("%v: %v", c.cfg, err)
		}
	}
	var p *Problem
	err := (&Server{}).fail(checkConfig(domain.KindService, map[string]any{"cpuLimit": 0.05}))
	if !errors.As(err, &p) || p.Code != "invalid" || p.Status != 422 || len(p.Errors) != 1 || p.Errors[0].Location != "config.cpuLimit" || p.Errors[0].Value != 0.05 {
		t.Fatalf("%+v", err)
	}
}

// TestAppliedDomains (D75): the card's domains come from the applied
// document, not the draft shown on the canvas: web only, generated first.
func TestAppliedDomains(t *testing.T) {
	svc := func(doms ...map[string]any) *domain.Resource {
		list := make([]any, len(doms))
		for i, d := range doms {
			list[i] = d
		}
		return &domain.Resource{Kind: domain.KindService, Name: "web", Spec: mustJSON(resourceSpec{Config: map[string]any{"domains": list}})}
	}
	d := func(kind, host string) map[string]any { return map[string]any{"kind": kind, "host": host} }
	head := &domain.Document{Resources: map[string]*domain.Resource{"r1": svc(d("custom", "www.example.com"), d("tcp", "tcp.kild.dev"), d("generated", "web-a1.kild.dev"),
		d("udp", "udp.kild.dev"), d("generated", ""), d("generated", "web-b2.kild.dev"), d("custom", "www.example.com"))}}
	draft := &domain.Document{Resources: map[string]*domain.Resource{"r1": svc(d("generated", "staged.kild.dev")), "r2": svc(d("generated", "new.kild.dev"))}}
	v := &viewCtx{envID: "e", doc: draft, applied: head}
	got := v.resource("r1", draft.Resources["r1"]).Applied
	want := []AppliedDomain{{"generated", "web-a1.kild.dev"}, {"generated", "web-b2.kild.dev"}, {"custom", "www.example.com"}}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: %+v, want %+v", i, got[i], want[i])
		}
	}
	if got := v.resource("r2", draft.Resources["r2"]).Applied; got != nil {
		t.Errorf("a staged service has applied domains: %+v", got)
	}
}

// TestUniqueHost (D75): a second domain of a service never repeats a host,
// even with no random suffix (ui.forms.domains.suffix_length 0).
func TestUniqueHost(t *testing.T) {
	taken := map[string]bool{"web.kild.dev": true, "web-2.kild.dev": true}
	for in, want := range map[string]string{"web.kild.dev": "web-3.kild.dev", "api.kild.dev": "api.kild.dev", "web": "web"} {
		if got := uniqueHost(in, taken); got != want {
			t.Errorf("uniqueHost(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("a", 63) + ".kild.dev"
	if got := uniqueHost(long, map[string]bool{long: true}); got != strings.Repeat("a", 61)+"-2.kild.dev" {
		t.Errorf("long label: %q", got)
	}
}

// Every field's own default must pass validation: a new service is staged with them.
func TestConfigDefaultsValidate(t *testing.T) {
	for _, k := range []domain.ResourceKind{domain.KindService, domain.KindDatabase, domain.KindBucket, domain.KindVolume} {
		var s struct {
			Properties map[string]struct {
				Default any `json:"default"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(configSchemaFor(k), &s); err != nil {
			t.Fatal(err)
		}
		cfg := map[string]any{}
		for name, p := range s.Properties {
			if p.Default != nil {
				cfg[name] = p.Default
			}
		}
		if err := checkConfig(k, cfg); err != nil {
			t.Errorf("%s defaults refused: %v", k, err)
		}
	}
}

// TestDomainConfigTargetPort (D73): a template's web domain on another port
// than PORT keeps it as its targetPort; one on PORT follows the service.
func TestDomainConfigTargetPort(t *testing.T) {
	ds := []templates.PlanDomain{{Kind: "http", Port: 9000, Host: "s3.example.com"}, {Kind: "http", Port: 9001, Host: "console.example.com"}, {Kind: "tcp", Port: 5432}}
	for _, port := range []string{"9000", "", "${{ shared.PORT }}"} {
		got := domainConfig(ds, port)
		tp := func(i int) any { return got[i].(map[string]any)["targetPort"] }
		if tp(0) != nil || tp(1) != 9001.0 || tp(2) != nil {
			t.Errorf("PORT %q: %v", port, got)
		}
	}
	if got := domainConfig(ds, "9001"); got[0].(map[string]any)["targetPort"] != 9000.0 || got[1].(map[string]any)["targetPort"] != nil {
		t.Errorf("PORT 9001: %v", got)
	}
}

// TestPlanDomainsTwoGenerated (D75): a template service with two web domains
// (minio's API and console) gets a generated host for each, distinct also
// without a random suffix, within ui.forms.domains.max_generated.
func TestPlanDomainsTwoGenerated(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	s := &Server{cfg: cfg}
	proj := config.Ref{Scope: config.ScopeProject, ID: "p1"}
	chain := config.Chain{{Scope: config.ScopeInstance}, proj}
	plan := func() *templates.Plan {
		return &templates.Plan{Resources: []templates.Resource{{Name: "MinIO", Domains: []templates.PlanDomain{{Kind: "http", Port: 9000}, {Kind: "http", Port: 9001}}}}}
	}
	for _, suffix := range []int{4, 0} {
		if err := cfg.Set(proj, "ui.forms.domains.suffix_length", suffix, "test"); err != nil {
			t.Fatal(err)
		}
		p := plan()
		if err := s.planDomains(p, chain); err != nil {
			t.Fatal(err)
		}
		a, b := p.Resources[0].Domains[0].Host, p.Resources[0].Domains[1].Host
		if a == "" || b == "" || a == b || !strings.HasPrefix(a, "minio") || !strings.HasSuffix(b, ".kild.localhost") {
			t.Errorf("suffix %d: hosts %q and %q", suffix, a, b)
		}
		if suffix == 0 && (a != "minio.kild.localhost" || b != "minio-2.kild.localhost") {
			t.Errorf("no suffix: hosts %q and %q", a, b)
		}
	}
	if err := cfg.Set(proj, "ui.forms.domains.max_generated", 1, "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.planDomains(plan(), chain); err == nil || !strings.Contains(err.Error(), "max_generated") {
		t.Errorf("over max_generated: %v", err)
	}
}
