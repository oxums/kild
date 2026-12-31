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
