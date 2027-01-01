package parity

import (
	"slices"
	"strings"
	"testing"
)

// D417, D418: the server says what it makes of its memory, what it did about it, and who would sleep.
func TestHostMemoryState(t *testing.T) {
	c := item(t, "runops.memory-ladder")
	p := newProject(t, c)
	id := p.service(t, "api", map[string]any{"memoryPriority": "low"}, nil)
	if st := p.deployOne(t, id); st.State != "active" {
		t.Fatalf("the service went %s: %s", st.State, st.Message)
	}
	var m struct {
		State, Reason, Pressured, Error string
		Room                            struct{ LowBytes uint64 }
		Steps                           []any
		Order                           []struct {
			ResourceID              string
			MemoryBytes, FreesBytes uint64
		}
	}
	c.ok(t, "GET", "/v1/instance/memory", nil, &m)
	if !slices.Contains([]string{"fine", "tight", "short"}, m.State) || m.Steps == nil || (m.Pressured != "") != (m.State == "short") {
		t.Errorf("state %q (%s), pressured %q, steps %v", m.State, m.Reason, m.Pressured, m.Steps)
	}
	if m.Error == "" && m.Room.LowBytes == 0 {
		t.Error("it does not say below which line room is little")
	}
	i := slices.IndexFunc(m.Order, func(v struct {
		ResourceID              string
		MemoryBytes, FreesBytes uint64
	}) bool {
		return v.ResourceID == id
	})
	if i < 0 || m.Order[i].FreesBytes == 0 || m.Order[i].FreesBytes >= m.Order[i].MemoryBytes {
		t.Errorf("a low service is in line, with what its sleep frees and not its files: %+v", m.Order)
	}
	_, _, settings, err := c.raw("GET", "/v1/config", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"memory.pressure.critical_percent", "memory.pressure.lookahead", "memory.pressure.min_gain", "memory.pressure.build_wait", "memory.reclaim.enabled"} {
		if !strings.Contains(string(settings), `"`+k+`"`) {
			t.Errorf("%s is no setting", k)
		}
	}
}

// TestSwapSettings: who manages a machine's swap and what a service may have there are kept,
// shown where people look for them, and refused when they mean nothing (D408, D409).
func TestSwapSettings(t *testing.T) {
	c := item(t, "runops.swap")
	p := newProject(t, c)
	id := p.service(t, "api", map[string]any{"memoryLimit": 512 << 20, "memorySwap": "64MiB"}, nil)
	if st := p.deployOne(t, id); st.State != "active" {
		t.Fatalf("a service with a swap limit went %s: %s", st.State, st.Message)
	}
	if got := p.view(t).res(t, id).Config["memorySwap"]; got != "64MiB" {
		t.Errorf("memorySwap after deploying: %v", got)
	}
	if err := c.call("POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{"memorySwap": "lots"}}}, nil); err == nil {
		t.Error("a swap limit of lots was accepted")
	}
	var on struct {
		Machines []struct{ Node, ManagedBy, Problem string }
	}
	c.ok(t, "GET", "/v1/resources/"+id+"/swap", nil, &on)
	if len(on.Machines) != 1 || on.Machines[0].Node != "server" {
		t.Errorf("where it may swap: %+v", on)
	}

	for _, by := range []string{"system", "kild", "default"} {
		var server struct{ Swap string }
		c.ok(t, "PATCH", "/v1/nodes/server", map[string]any{"swap": by}, &server)
		if by != "default" && server.Swap != by || by == "default" && server.Swap != "" {
			t.Errorf("after %s the server's swap is managed by %q", by, server.Swap)
		}
	}
	var m struct {
		Error string
		Swap  *struct {
			ManagedBy string
			Chosen    bool
			Areas     []any
			Services  []struct{ ResourceID, Setting string }
		}
	}
	c.ok(t, "GET", "/v1/instance/memory?node=server", nil, &m)
	if m.Error == "" && (m.Swap == nil || m.Swap.ManagedBy != "kild" || m.Swap.Chosen || m.Swap.Areas == nil || !slices.ContainsFunc(m.Swap.Services, func(x struct{ ResourceID, Setting string }) bool {
		return x.ResourceID == id && x.Setting == "64mib"
	})) {
		t.Errorf("the server's swap: %+v", m.Swap)
	}
}
