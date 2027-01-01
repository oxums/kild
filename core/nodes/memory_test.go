package nodes

import (
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/hostmem"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// The server asks a node how it is off for memory, and hears in words when it cannot say (D417).
func TestReadMemory(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	node := m.id.NodeID
	_, err := r.s.ReadMemory(r.ctx, node, hostmem.Ask{})
	if err == nil || !strings.Contains(err.Error(), "berlin-1 runs an older version of Kild") || !strings.HasSuffix(err.Error(), "kild nodes update berlin-1") {
		t.Errorf("an older agent: %v", err)
	}
	say := func(f func(*nodev1.ReadMemoryRequest) (*connect.Response[nodev1.ReadMemoryResponse], error)) {
		m.memory.Store(&f)
	}
	say(func(q *nodev1.ReadMemoryRequest) (*connect.Response[nodev1.ReadMemoryResponse], error) {
		out := &nodev1.ReadMemoryResponse{Memory: &nodev1.Memory{Total: 8 << 30, Available: 3 << 30, SwapTotal: 2 << 30, SwapFree: 1 << 30}}
		if q.Swap {
			out.Swap = &nodev1.Swap{Areas: []*nodev1.SwapArea{{Name: "/swapfile", Size: 2 << 30}}}
		}
		return connect.NewResponse(out), nil
	})
	a, err := r.s.ReadMemory(r.ctx, node, hostmem.Ask{Swap: true})
	if err != nil || a.AvailableBytes != 3<<30 || a.SwapTotalBytes != 2<<30 || a.Swap == nil || len(a.Swap.Areas) != 1 {
		t.Errorf("%+v %v", a, err)
	}
	say(func(*nodev1.ReadMemoryRequest) (*connect.Response[nodev1.ReadMemoryResponse], error) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot read /proc/meminfo"))
	})
	if _, err = r.s.ReadMemory(r.ctx, node, hostmem.Ask{}); err == nil || err.Error() != "berlin-1: cannot read /proc/meminfo" {
		t.Errorf("%v", err)
	}
	if _, err = r.s.ReadMemory(r.ctx, "nd_gone", hostmem.Ask{}); err == nil {
		t.Error("a node that is not there answers")
	}
}

// Who manages a node's swap stays with the node, also over a restart, until somebody goes back to the default.
func TestSwapBy(t *testing.T) {
	r := newRig(t)
	m, _ := r.joined("berlin-1")
	is := func(want string) {
		t.Helper()
		if by, n := r.s.SwapBy(m.id.NodeID), r.node("berlin-1"); by != want || n.Swap != want {
			t.Errorf("managed by %q, shown as %q, want %q", by, n.Swap, want)
		}
	}
	is("")
	must(t, r.s.SetServing(r.ctx, "berlin-1", Serving{Swap: ptr("system")}))
	is("system")
	must(t, r.s.SetServing(r.ctx, "berlin-1", Serving{Region: ptr("eu")})) // another change leaves it
	is("system")
	r.close()
	r.open()
	is("system")
	must(t, r.s.SetServing(r.ctx, "berlin-1", Serving{Swap: ptr("default")}))
	is("")
	if r.s.SwapBy("nd_gone") != "" {
		t.Error("a node that is not there has a choice")
	}
}
