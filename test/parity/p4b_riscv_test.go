package parity

import (
	"slices"
	"testing"
)

// P4b riscv64 (docs/36, D378) through the public API. Without a network here
// no registry answers, and that is the case that has to hold everywhere: what
// nobody knows is no warning, and no failed deploy. The warnings themselves
// are TestImageWarnings (core/api), Kild as a riscv64 program is riscv.yml.

func TestArchitectures(t *testing.T) {
	c := item(t, "runtime.riscv64")
	p := newProject(t, c)
	app := p.service(t, "app", nil, nil)

	type choice struct{ Architecture, Runs, Detail string }
	var env struct {
		Warn          bool
		Architecture  string
		Architectures []choice
		Warnings      []struct{ ResourceID, Message string }
	}
	c.ok(t, "GET", p.envPath()+"/images/platforms", nil, &env)
	native := func(x choice) bool { return x.Architecture == env.Architecture && x.Runs == "native" }
	if !env.Warn || len(env.Architectures) != 3 || !slices.ContainsFunc(env.Architectures, native) {
		t.Errorf("how each architecture runs here: %s", toJSON(env))
	}
	for _, x := range env.Architectures {
		if x.Detail == "" {
			t.Errorf("%s says nothing", x.Architecture)
		}
	}

	var one struct {
		Known  bool
		Reason string
	}
	c.ok(t, "GET", "/v1/images/platforms?ref=registry.invalid/nobody/knows:1&architecture=riscv64", nil, &one)
	if one.Known || one.Reason == "" {
		t.Errorf("an image nobody can look up: %s", toJSON(one))
	}
	p.update(t, app, map[string]any{"source": map[string]any{"image": "registry.invalid/nobody/knows:1"}})
	c.ok(t, "GET", p.envPath()+"/images/platforms", nil, &env)
	if len(env.Warnings) != 0 {
		t.Errorf("a warning about what nobody knows: %s", toJSON(env.Warnings))
	}

	// Every setting of it can be changed without a restart, and the switch is one.
	c.ok(t, "PUT", "/v1/config/environment/images.platforms.warn?id="+p.Env, map[string]any{"value": false}, nil)
	c.ok(t, "GET", p.envPath()+"/images/platforms", nil, &env)
	if env.Warn {
		t.Error("images.platforms.warn off is not seen")
	}
}
