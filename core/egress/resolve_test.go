package egress

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// projectsOnly answers GetProject (the config chain's workspace lookup) and nothing else.
type projectsOnly struct{ store.Store }

func (projectsOnly) GetProject(_ context.Context, id string) (*domain.Project, error) {
	return &domain.Project{ID: id}, nil
}

// The project's allow-list is a hard limit: a service can narrow it, never widen it.
func TestResolveProjectAllowListIsACeiling(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	prj := config.Ref{Scope: config.ScopeProject, ID: "prj_1"}
	if err := cfg.Set(prj, SetMode.Key, "allowlist", "t"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(prj, SetAllow.Key, []any{"*.github.com", "api.stripe.com"}, "t"); err != nil {
		t.Fatal(err)
	}
	s := &Service{cfg: cfg, st: projectsOnly{}}
	svc := func(mode string, list ...string) *domain.Resource {
		spec, _ := json.Marshal(map[string]any{"config": map[string]any{"egressMode": mode, "egressAllow": list}})
		return &domain.Resource{Spec: spec}
	}
	for _, c := range []struct {
		name           string
		r              *domain.Resource
		mode           string
		allow, ignored []string
	}{
		{"open can't widen", svc("open", "evil.com"), "allowlist", []string{"*.github.com", "api.stripe.com"}, []string{"evil.com"}},
		{"inherit keeps the project's", svc("inherit"), "allowlist", []string{"*.github.com", "api.stripe.com"}, nil},
		{"allowlist narrows", svc("allowlist", "api.github.com", "evil.com"), "allowlist", []string{"api.github.com"}, []string{"evil.com"}},
	} {
		eff, err := s.Resolve("prj_1", "", c.r)
		if err != nil {
			t.Fatal(err)
		}
		if eff.Mode != c.mode || !slices.Equal(eff.Allow, c.allow) || !slices.Equal(eff.Ignored, c.ignored) {
			t.Errorf("%s: %+v, want mode %s allow %v ignored %v", c.name, eff, c.mode, c.allow, c.ignored)
		}
	}
}
