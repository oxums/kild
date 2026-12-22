package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac/ts"
)

// Edge case 17 of docs/33 "iacts": every keyword of every settings schema has
// a type, so a new one is noticed here and not as a field typed unknown.
func TestGeneratorCoversSchemas(t *testing.T) {
	kinds := iacKinds()
	if len(kinds) != len(domain.ResourceKinds) {
		t.Fatalf("%d kinds of %d", len(kinds), len(domain.ResourceKinds))
	}
	file, unknown := ts.Generate(ts.Input{Kinds: kinds})
	if len(unknown) > 0 {
		t.Errorf("core/iac/ts/schema.go does not know: %q", unknown)
	}
	if len(file) < 10_000 {
		t.Errorf("only %d bytes", len(file))
	}
}

// The templates a single database() call can stand for, without the placeholder they are rendered with.
func TestProjectFileTemplates(t *testing.T) {
	c, err := catalogOrFail()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: config.NewResolver(nil, nil)}
	got := map[string]ts.Template{}
	for _, d := range c.Databases() {
		if x, ok := s.iacTemplate(d.Template, config.Chain{{Scope: config.ScopeInstance}}); ok {
			got[x.ID] = x
		}
	}
	for _, id := range []string{"postgres", "mysql", "mariadb", "redis"} {
		x, ok := got[id]
		if !ok {
			t.Errorf("no %s", id)
			continue
		}
		secrets := 0
		for _, v := range x.Variables {
			if v.Secret {
				secrets++
			}
		}
		if x.Image == "" || len(x.Volumes) == 0 || x.Volumes[0].MountPath == "" || secrets == 0 {
			t.Errorf("%s: %+v", id, x)
		}
	}
	raw, _ := json.Marshal(got)
	if s := string(raw); len(got) < 8 || strings.Contains(s, "kild-template-name") {
		t.Errorf("%d templates: %s", len(got), s)
	}
}
