package parity

import (
	"net/http"
	"runtime"
	"strings"
	"testing"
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
	c.fails(t, http.StatusNotFound, "not_found", "POST", "/v1/nodes/nowhere/emulation/"+l.Machines[0].Emulators[0].Architecture, nil)
}
