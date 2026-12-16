package parity

import (
	"encoding/json"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

// P3 runtime (docs/28, runtime agent; D90, D91): a sandbox lives its whole
// life on a backend that can checkpoint (c/fake in kild dev stands in for
// c/gvisor on systrap, no KVM), and a service on the other architecture is
// deployed for that platform and labelled emulated. Public API only.

type sandboxView struct {
	ID, Name, State, Backend, Network, FromSnapshot string
	CanCheckpoint                                   bool
}

func waitSandbox(t *testing.T, c *client, id, state string) sandboxView {
	t.Helper()
	var v sandboxView
	eventually(t, func() string { return "sandbox " + id + " never became " + state + ": " + v.State }, func() bool {
		v = sandboxView{}
		c.ok(t, "GET", "/v1/sandboxes/"+id, nil, &v)
		return v.State == state
	})
	return v
}

func runIn(t *testing.T, c *client, id, cmd string) (stdout string, code int) {
	t.Helper()
	var r struct {
		ExitCode int
		Stdout   string
	}
	c.ok(t, "POST", "/v1/sandboxes/"+id+"/exec", map[string]any{"command": cmd}, &r)
	return r.Stdout, r.ExitCode
}

func TestSandboxesLifecycle(t *testing.T) {
	c := item(t, "sandboxes.lifecycle")
	p := newProject(t, c)

	// Created, answered at once, then running.
	var sb sandboxView
	c.ok(t, "POST", p.envPath()+"/sandboxes?wait=false", map[string]any{"name": "agent-1"}, &sb)
	sb = waitSandbox(t, c, sb.ID, "running")
	if !sb.CanCheckpoint || sb.Network == "" {
		t.Fatalf("created: %+v (want a backend that can checkpoint)", sb)
	}

	// Commands: one-shot and streamed.
	if out, code := runIn(t, c, sb.ID, "echo hello"); out != "hello\n" || code != 0 {
		t.Errorf("exec: %q exit %d", out, code)
	}
	code, _, body, err := c.raw("POST", "/v1/sandboxes/"+sb.ID+"/exec/stream", map[string]any{"command": "echo streamed"})
	if err != nil || code != http.StatusOK {
		t.Fatalf("exec/stream: %d %v %s", code, err, body)
	}
	var streamed strings.Builder
	exit := -1
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var ch struct {
			Stdout   string
			ExitCode *int
		}
		if err := json.Unmarshal([]byte(line), &ch); err != nil {
			t.Fatalf("exec/stream line %q: %v", line, err)
		}
		streamed.WriteString(ch.Stdout)
		if ch.ExitCode != nil {
			exit = *ch.ExitCode
		}
	}
	if streamed.String() != "streamed\n" || exit != 0 {
		t.Errorf("exec/stream: %q exit %d", streamed.String(), exit)
	}

	// Files through the file API, with the sandbox's id.
	c.ok(t, "PUT", "/v1/resources/"+sb.ID+"/fs/upload?path=/notes.txt&overwrite=true", "state before pause", nil)
	read := func(id string) string {
		code, _, b, err := c.raw("GET", "/v1/resources/"+id+"/fs/download?path=/notes.txt", nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("download from %s: %d %v %s", id, code, err, b)
		}
		return string(b)
	}
	const want = `"state before pause"` // the client sends JSON
	if got := read(sb.ID); got != want {
		t.Fatalf("file: %q", got)
	}

	// Paused: nothing runs; resumed: where it was.
	c.ok(t, "POST", "/v1/sandboxes/"+sb.ID+"/pause", nil, &sb)
	if sb.State != "paused" {
		t.Fatalf("pause: %+v", sb)
	}
	c.fails(t, 409, "paused", "POST", "/v1/sandboxes/"+sb.ID+"/exec", map[string]any{"command": "echo x"})
	c.ok(t, "POST", "/v1/sandboxes/"+sb.ID+"/resume", map[string]any{}, &sb)
	if sb.State != "running" || read(sb.ID) != want {
		t.Fatalf("resume: %+v", sb)
	}

	// Snapshot (it keeps running), and a new sandbox from it.
	var snap struct{ ID, SandboxID string }
	c.ok(t, "POST", "/v1/sandboxes/"+sb.ID+"/snapshots", map[string]any{"name": "warm"}, &snap)
	if snap.SandboxID != sb.ID {
		t.Fatalf("snapshot: %+v", snap)
	}
	var fork sandboxView
	c.ok(t, "POST", p.envPath()+"/sandboxes", map[string]any{"snapshot": snap.ID}, &fork)
	if fork.State != "running" || fork.FromSnapshot != snap.ID || read(fork.ID) != want {
		t.Fatalf("from snapshot: %+v", fork)
	}
	var list struct{ Items []sandboxView }
	c.ok(t, "GET", p.envPath()+"/sandboxes", nil, &list)
	if len(list.Items) != 2 {
		t.Errorf("list: %d sandboxes, want 2", len(list.Items))
	}

	// Deleted: gone from the list; the snapshot stays until deleted.
	for _, id := range []string{sb.ID, fork.ID} {
		c.ok(t, "DELETE", "/v1/sandboxes/"+id, nil, nil)
		c.fails(t, 404, "", "GET", "/v1/sandboxes/"+id, nil)
	}
	c.ok(t, "DELETE", "/v1/sandbox-snapshots/"+snap.ID, nil, nil)
}

func TestRuntimeEmulatedArch(t *testing.T) {
	c := item(t, "runtime.emulated-arch")
	p := newProject(t, c)
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	// The project picks the other architecture; a second service keeps the host's.
	c.ok(t, "PUT", "/v1/config/project/runtime.architecture?id="+p.ID, map[string]any{"value": other}, nil)
	emu := p.service(t, "emu", nil, nil)
	native := p.service(t, "native", map[string]any{"architecture": runtime.GOARCH}, nil)
	p.apply(t, true, "parity: architectures")
	p.waitActive(t, emu)
	p.waitActive(t, native)

	arch := func(id string) (string, bool) {
		var out []struct {
			State, Architecture string
			Emulated            bool
		}
		c.ok(t, "GET", "/v1/resources/"+id+"/deployments", nil, &out)
		if len(out) == 0 {
			t.Fatalf("%s has no deployments", id)
		}
		return out[0].Architecture, out[0].Emulated
	}
	if a, e := arch(emu); a != other || !e {
		t.Errorf("project on %s: deployment says %q emulated=%v", other, a, e)
	}
	if a, e := arch(native); a != runtime.GOARCH || e {
		t.Errorf("service pinned to the host's %s: deployment says %q emulated=%v", runtime.GOARCH, a, e)
	}
}
