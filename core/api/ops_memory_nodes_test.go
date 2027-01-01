package api_test

import (
	"net/http"
	"runtime"
	"strings"
	"testing"
)

// TestSwapOfMachines: who manages the swap is picked for the server and for each node alone,
// shown again, and taken back. What a machine cannot say comes as a sentence, not as a failure (D408).
func TestSwapOfMachines(t *testing.T) {
	h := nodeHarness(t)
	owner := h.setupOwner()
	owner.node("berlin")
	type view struct{ Swap string }
	type memory struct {
		Error string
		Swap  *struct {
			ManagedBy string
			Chosen    bool
		}
	}
	for _, m := range []string{"server", "berlin"} {
		for _, by := range []string{"system", "kild", "default"} {
			var n view
			owner.ok("PATCH", "/v1/nodes/"+m, map[string]any{"swap": by}, &n)
			want := strings.TrimPrefix(by, "default")
			if n.Swap != want {
				t.Errorf("%s after %s: %q", m, by, n.Swap)
			}
			if owner.ok("GET", "/v1/nodes/"+m, nil, &n); n.Swap != want {
				t.Errorf("%s after %s, read again: %q", m, by, n.Swap)
			}
			var x memory
			owner.ok("GET", "/v1/instance/memory?node="+m, nil, &x)
			switch {
			case m == "berlin": // this one plays an agent from before the question
				if !strings.Contains(x.Error, "kild nodes update berlin") || x.Swap != nil {
					t.Errorf("an older agent: %+v", x)
				}
			case runtime.GOOS != "linux":
				if x.Error == "" {
					t.Error("nobody says that this machine cannot tell")
				}
			case x.Swap == nil || x.Swap.Chosen != (want != "") || want != "" && x.Swap.ManagedBy != want:
				t.Errorf("%s: %+v %+v", by, x, x.Swap)
			}
		}
	}
	var both struct{ Swap, Region string }
	if owner.ok("PATCH", "/v1/nodes/server", map[string]any{"swap": "system", "region": "eu"}, &both); both.Swap != "system" || both.Region != "eu" {
		t.Errorf("both at once: %+v", both)
	}
	owner.fails(http.StatusUnprocessableEntity, "", "PATCH", "/v1/nodes/berlin", map[string]any{"swap": "never"})
	owner.fails(http.StatusConflict, "server_machine", "PATCH", "/v1/nodes/server", map[string]any{"swap": "kild", "name": "x"})
	owner.fails(http.StatusNotFound, "", "GET", "/v1/instance/memory?node=munich", nil)
	owner.fails(http.StatusNotFound, "", "GET", "/v1/resources/res_none/swap", nil)
}
