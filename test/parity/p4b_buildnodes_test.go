package parity

import (
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/buildhost"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// P4b emulation (docs/36, D391) through the public API. This Kild has no agent, so nothing can be turned
// on: this proves what is said and what is refused. That it works on a kernel: scripts/test-emulation.sh.

func TestEmulation(t *testing.T) {
	c := item(t, "nodes.emulation")
	var l struct {
		Machines []struct {
			Node, Architecture string
			Emulators          []struct{ Architecture, State, Fix, Command string }
		}
	}
	c.ok(t, "GET", "/v1/nodes/emulation", nil, &l)
	if len(l.Machines) != 1 || l.Machines[0].Node != "server" || l.Machines[0].Architecture != runtime.GOARCH || len(l.Machines[0].Emulators) != 2 {
		t.Fatalf("one machine and the two processors it is not: %s", toJSON(l))
	}
	for _, x := range l.Machines[0].Emulators {
		if x.Architecture == runtime.GOARCH || x.State == "blocked" && x.Fix+x.Command == "" {
			t.Errorf("what is in the way comes with the way out: %s", toJSON(x))
		}
		path := "/v1/nodes/server/emulation/" + x.Architecture
		if x.State != "blocked" {
			continue // this machine emulates it already
		}
		if p := c.fails(t, http.StatusConflict, "emulation_blocked", "POST", path, nil); !strings.Contains(p.Detail, x.Fix) {
			t.Errorf("the refusal says %q, not the fix %q", p.Detail, x.Fix)
		}
		c.ok(t, "DELETE", path, nil, nil) // off already
	}
	c.fails(t, http.StatusUnprocessableEntity, "own_processor", "POST", "/v1/nodes/server/emulation/"+runtime.GOARCH, nil)
	c.fails(t, http.StatusNotFound, "node_not_found", "POST", "/v1/nodes/nowhere/emulation/"+l.Machines[0].Emulators[0].Architecture, nil)
}

// What a second machine is for (D413). That it builds, and how the image gets here:
// TestBuildOnAnotherMachine in core/api, and scripts/two-nodes.sh --builds.
func TestNodeBuilds(t *testing.T) {
	c := item(t, "nodes.builds")
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	opsSet(t, c, "cluster.listen.default", "127.0.0.1:"+strconv.Itoa(port))
	opsSet(t, c, "cluster.advertise", "127.0.0.1") // the second machine is this one (D426)
	opsSet(t, c, "cluster.heartbeat.interval", 1000)
	var join struct {
		Token, Command, Role string
		Listener             struct{ Address string }
	}
	c.ok(t, "POST", "/v1/nodes/join-tokens", map[string]any{"name": "forge", "role": "builds"}, &join)
	if join.Role != "builds" || !strings.HasSuffix(join.Command, " --only-builds") {
		t.Errorf("the command: %+v", join)
	}
	m := nodetest.Join(t, join.Token, []string{join.Listener.Address}, "forge.example", func(m *nodetest.Machine) {
		m.Builds.Store(&nodev1.NodeBuilds{Problem: buildhost.NoRoot})
	})
	var n struct {
		State, Detail, Role string
		Builds              struct {
			OK      bool
			Command string
		}
	}
	until := func(state string) {
		t.Helper()
		eventually(t, func() string { return "the node never was " + state + ": " + toJSON(n) }, func() bool {
			c.ok(t, "GET", "/v1/nodes/forge", nil, &n)
			return n.State == state
		})
	}
	until("not_ready")
	if n.Role != "builds" || n.Builds.OK || n.Builds.Command == "" {
		t.Errorf("what is in the way comes with the way out: %s", toJSON(n))
	}
	m.Builds.Store(&nodev1.NodeBuilds{})
	until("ready")
	c.fails(t, http.StatusConflict, "node_not_usable", "POST", newProject(t, c).envPath()+"/sandboxes", map[string]any{"node": "forge"})

	role := func(to string) map[string]any { return map[string]any{"role": to} }
	c.ok(t, "PUT", "/v1/nodes/forge/role", role("services"), nil) // the server builds, so nothing is lost
	if p := c.fails(t, http.StatusPreconditionRequired, "confirmation_required", "PUT", "/v1/nodes/forge/role", role("builds")); !strings.Contains(p.Detail, "source code") || !strings.Contains(p.Detail, "build secrets") {
		t.Errorf("it asks %q", p.Detail)
	}
	if c.ok(t, "GET", "/v1/nodes/forge", nil, &n); n.Role != "services" {
		t.Errorf("it is for %s without an answer", n.Role)
	}
	c.ok(t, "PUT", "/v1/nodes/forge/role?confirm=true", role("builds"), nil)
	c.ok(t, "DELETE", "/v1/nodes/forge?confirm=forge", nil, nil)
}
