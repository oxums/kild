package parity

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// P4 warm sandboxes and builds in a microVM (docs/33, D359) through the public
// API, on backends that behave as the contracts say. Real VMs, their copies and
// the times are `just test-kvm snapshots builds`.

func TestSandboxPool(t *testing.T) {
	c := item(t, "sandboxes.pool")
	p := newProject(t, c)
	type pool struct {
		Enabled          bool
		Reason           string
		Snapshots        int
		Running          int
		Served, Missed   int
		Nodes            []struct{ Backend, Name string }
		Templates        []struct{ ID, EnvironmentID, State string }
		MaxBytes         int64
		MaxMemoryPercent int
	}
	read := func() (out pool) {
		c.ok(t, "GET", "/v1/sandboxes/pool", nil, &out)
		return out
	}

	// Nothing here has warm starts yet: it says what they need.
	if got := read(); got.Enabled || !strings.Contains(got.Reason, "c/microvm") {
		t.Errorf("without a backend for it: %s", toJSON(got))
	}

	const name = "Parity warm starts"
	var ci struct{ ID string }
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "c/fake", "name": name, "config": map[string]any{"warmPool": true, "pullSeconds": 0, "startSeconds": 0.1}}, &ci)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+ci.ID+"?confirm="+url.QueryEscape(name), nil, nil) })
	opsSet(t, c, "sandbox.backend", ci.ID)

	type warm struct {
		sandboxView
		StartedFrom, StartNote string
		StartMs                int64
	}
	start := func(name string) (out warm) {
		c.ok(t, "POST", p.envPath()+"/sandboxes?wait=false", map[string]any{"name": name}, &out)
		id := out.ID
		waitSandbox(t, c, id, "running")
		c.ok(t, "GET", "/v1/sandboxes/"+id, nil, &out)
		t.Cleanup(func() { _ = c.call("DELETE", "/v1/sandboxes/"+id+"?confirm=true", nil, nil) })
		return out
	}

	// The first starts cold and a template is made of it; the next starts from that.
	first := start("first")
	if first.StartedFrom != "cold" || first.StartMs <= 0 {
		t.Fatalf("the first: %+v", first)
	}
	var got pool
	eventually(t, func() string { return "no template was made: " + toJSON(got) }, func() bool {
		got = read()
		return len(got.Templates) == 1 && got.Templates[0].State == "ready"
	})
	if got.Templates[0].EnvironmentID != p.Env || len(got.Nodes) != 1 || got.Nodes[0].Backend != ci.ID {
		t.Errorf("the pool: %s", toJSON(got))
	}
	second := start("second")
	if second.StartedFrom != "snapshot" || second.StartMs <= 0 {
		t.Errorf("the second: %+v", second)
	}
	if got = read(); got.Served != 1 || got.Missed != 1 {
		t.Errorf("starts: %s", toJSON(got))
	}

	// Paused, it goes on from its own memory.
	c.ok(t, "POST", "/v1/sandboxes/"+second.ID+"/pause", nil, nil)
	waitSandbox(t, c, second.ID, "paused")
	c.ok(t, "POST", "/v1/sandboxes/"+second.ID+"/resume", map[string]any{}, nil)
	waitSandbox(t, c, second.ID, "running")
	if c.ok(t, "GET", "/v1/sandboxes/"+second.ID, nil, &second); second.StartedFrom != "resume" {
		t.Errorf("resumed: %+v", second)
	}

	// Its size is the settings', in one request; what is refused changes nothing.
	for _, k := range []string{"sandbox.pool.snapshots", "sandbox.pool.running"} {
		t.Cleanup(func() { _ = c.call("DELETE", "/v1/config/instance/"+k, nil, nil) })
	}
	before := got
	c.ok(t, "PUT", "/v1/sandboxes/pool", map[string]any{"running": 1}, &got)
	if got.Running != 1 || got.Snapshots != before.Snapshots {
		t.Errorf("one machine ready: %s", toJSON(got))
	}
	c.fails(t, http.StatusUnprocessableEntity, "", "PUT", "/v1/sandboxes/pool", map[string]any{"snapshots": 1, "maxMemoryPercent": 101})
	if got = read(); got.Snapshots != before.Snapshots {
		t.Errorf("half of a refused change was written: %s", toJSON(got))
	}
	c.ok(t, "PUT", "/v1/sandboxes/pool", map[string]any{"running": 0}, nil)

	// A deleted template: the sandboxes made from it go on.
	c.ok(t, "DELETE", "/v1/sandboxes/pool/templates/"+got.Templates[0].ID, nil, nil)
	if got = read(); len(got.Templates) != 0 {
		t.Errorf("deleted: %s", toJSON(got))
	}
	if out, code := runIn(t, c, second.ID, "echo hello"); out != "hello\n" || code != 0 {
		t.Errorf("a sandbox of the deleted template: %q exit %d", out, code)
	}
}

func TestBuildMicrovmRefused(t *testing.T) {
	c := item(t, "build.microvm")
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": "isolated", "kind": "service", "source": map[string]string{"repo": "github.com/acme/isolated", "branch": "main"}})
	c.ok(t, "PUT", "/v1/config/project/builder.isolation?id="+p.ID, map[string]any{"value": "microvm"}, nil)
	p.apply(t, true, "parity: a build in a microVM")
	d := latestDeployment(t, c, id, finished)
	for _, want := range []string{"builder.isolation asks for a microVM", "kild config set builder.isolation container"} {
		if d.State != "failed" || !strings.Contains(d.Message, want) {
			t.Errorf("where no builder can: %q: %q does not say %q", d.State, d.Message, want)
		}
	}
	c.ok(t, "PUT", "/v1/config/project/builder.isolation?id="+p.ID, map[string]any{"value": "container"}, nil)
	c.ok(t, "POST", "/v1/resources/"+id+"/redeploy", nil, nil)
	p.waitActive(t, id)

	// What the whole server asks for, a project does not undo.
	opsSet(t, c, "builder.isolation", "microvm")
	c.ok(t, "POST", "/v1/resources/"+id+"/redeploy", nil, nil)
	if d := latestDeployment(t, c, id, finished); d.State != "failed" || !strings.Contains(d.Message, "builder.isolation asks for a microVM") {
		t.Errorf("a project went around the server's rule: %q: %q", d.State, d.Message)
	}
}
