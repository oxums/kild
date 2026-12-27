package parity

import (
	"strings"
	"testing"
)

// P4b limits for builds (docs/36, D393) through the public API. The builder
// here is b/fake, which has no BuildKit to limit, so this proves what is asked
// for and what is refused. That a real build is held to it: just test-root builds.

func TestBuildLimits(t *testing.T) {
	c := item(t, "build.limits")
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": "limited", "kind": "service", "source": map[string]string{"repo": "github.com/acme/limited", "branch": "main"}})
	const gib = 1 << 30
	var l struct {
		CPU, Memory struct {
			Value, Asked, Most float64
			Setting            string
			Ref                *struct{ Scope, ID string }
		}
		Notes []string
	}
	read := func() { c.ok(t, "GET", "/v1/build/limits?projectId="+p.ID, nil, &l) }
	if read(); l.CPU.Value != 0 || l.Memory.Value != 0 || len(l.Notes) != 0 {
		t.Errorf("before anybody set a limit: %s", toJSON(l))
	}

	c.ok(t, "PUT", "/v1/config/project/builder.limits.memory?id="+p.ID, map[string]any{"value": 1 * gib}, nil)
	if read(); l.Memory.Value != 1*gib || l.Memory.Setting != "builder.limits.memory" || l.Memory.Ref == nil || l.Memory.Ref.ID != p.ID {
		t.Errorf("the project's own: %s", toJSON(l))
	}
	p.apply(t, true, "parity: a build with a limit")
	d := latestDeployment(t, c, id, finished)
	for _, want := range []string{"at most 1 GiB of memory", "knows no limits", "nothing was built", "kild config set builder.limits.memory 0 --scope project --id " + p.ID} {
		if d.State != "failed" || !strings.Contains(d.Message, want) {
			t.Errorf("a builder that cannot limit: %q: %q does not say %q", d.State, d.Message, want)
		}
	}

	// No project gets past the server's bound.
	opsSet(t, c, "builder.limits.max_memory", gib/2)
	if read(); l.Memory.Value != gib/2 || l.Memory.Asked != 1*gib || l.Memory.Most != gib/2 || l.Memory.Setting != "builder.limits.max_memory" || len(l.Notes) != 1 {
		t.Errorf("over the server's bound: %s", toJSON(l))
	}
	opsSet(t, c, "builder.limits.max_memory", 0)
	c.ok(t, "PUT", "/v1/config/project/builder.limits.memory?id="+p.ID, map[string]any{"value": 0}, nil)
	c.ok(t, "POST", "/v1/resources/"+id+"/redeploy", nil, nil)
	p.waitActive(t, id)
}
