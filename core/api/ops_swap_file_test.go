package api_test

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

const swapPath = "/var/lib/kild-agent/kild-swap/swapfile"

// swapBox is a node with 8 GiB of memory: the swap file as its agent says it, and the swap its kernel lists.
type swapBox struct {
	mu     sync.Mutex
	file   *agentv1.SwapFile
	areas  []hostmem.SwapArea
	sets   []*agentv1.SetSwapFileRequest
	before func() // an admin's change reached the machine
	lost   error  // the answer to it is lost after it was done
}

func (b *swapBox) with(f func()) { b.mu.Lock(); defer b.mu.Unlock(); f() }

func (b *swapBox) asked() (n int) { b.with(func() { n = len(b.sets) }); return n }

func (b *swapBox) memory() hostmem.Answer {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := hostmem.Answer{HostMemory: hostmem.HostMemory{At: time.Now(), TotalBytes: 8 << 30, AvailableBytes: 6 << 30}, Swap: &hostmem.Swap{RootFS: "ext4", RootFree: 50 << 30, Areas: slices.Clone(b.areas)}}
	for _, x := range b.areas {
		a.SwapTotalBytes, a.SwapFreeBytes = a.SwapTotalBytes+x.SizeBytes, a.SwapFreeBytes+x.SizeBytes-x.UsedBytes
	}
	return a
}

func (b *swapBox) swapFile(set *agentv1.SetSwapFileRequest) (*agentv1.SwapFile, error) {
	if set != nil && b.before != nil {
		b.before()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if set == nil {
		return b.file, nil
	}
	b.sets = append(b.sets, set)
	b.areas = slices.DeleteFunc(b.areas, func(a hostmem.SwapArea) bool { return a.Name == swapPath })
	b.file = &agentv1.SwapFile{Path: swapPath, Filesystem: "ext4", FreeBytes: 50 << 30}
	if set.On {
		b.file.On, b.file.SizeBytes = true, set.SizeBytes
		b.areas = append(b.areas, hostmem.SwapArea{Name: swapPath, Kind: "file", SizeBytes: set.SizeBytes})
	}
	return b.file, b.lost
}

func (b *swapBox) join(m *nodetest.Machine) {
	m.Memory, m.SwapFile = b.memory, b.swapFile
	m.Arch.Store(runtime.GOARCH) // the one that images are pulled for here
}

func newSwapBox() *swapBox {
	return &swapBox{file: &agentv1.SwapFile{Path: swapPath, Filesystem: "ext4", FreeBytes: 50 << 30}}
}

type swapView struct {
	SwapFile *api.SwapFileView
	Swap     *struct {
		Services []struct {
			Name      string
			UsedBytes *int64
			NeedsSwap bool
		}
	}
}

func (c *client) swapOf(node string) (v swapView) {
	c.h.t.Helper()
	c.ok("GET", "/v1/instance/memory?node="+node, nil, &v)
	return v
}

// TestSwapFileOfANode: one click and what can go wrong between the server and the
// machine. It is asked once, after it was noted who did, and never for a size that
// does not fit; an answer that was lost is no reason for a second file.
func TestSwapFileOfANode(t *testing.T) {
	h := nodeHarness(t)
	owner := h.setupOwner()
	box := newSwapBox()
	m := owner.node("berlin", box.join)
	const add, remove = "/v1/nodes/berlin/swap-file", "/v1/nodes/berlin/swap-file/remove"

	f := owner.swapOf("berlin").SwapFile
	if f == nil || f.State != "none" || f.SuggestedBytes == 0 || f.MostBytes >= f.FreeBytes {
		t.Fatalf("%+v", f)
	}
	for _, size := range []uint64{1, f.MostBytes + 1<<20, math.MaxUint64} {
		owner.fails(http.StatusUnprocessableEntity, "swap_file_size", "POST", add, map[string]any{"sizeBytes": size})
	}
	owner.fails(http.StatusConflict, "swap_file_missing", "POST", remove, nil)
	if n := box.asked(); n != 0 {
		t.Fatalf("the machine was asked %d times", n)
	}

	var noted []string
	box.before = func() {
		noted = nil
		for _, e := range owner.audited("action=node.swap_file.&limit=10") {
			noted = append(noted, e.Action)
		}
	}
	box.with(func() {
		box.lost = connect.NewError(connect.CodeUnavailable, errors.New("the connection is gone"))
	})
	owner.fails(http.StatusBadGateway, "swap_file_failed", "POST", add, nil)
	if len(noted) != 1 || noted[0] != "node.swap_file.add" {
		t.Errorf("what the audit log had when the machine was asked: %v", noted)
	}
	box.with(func() { box.lost = nil })
	var now api.SwapFileView
	for range 2 {
		owner.ok("POST", add, nil, &now)
	}
	if now.State != "on" || now.SizeBytes != f.SuggestedBytes || box.asked() != 1 {
		t.Errorf("tried again: %+v, and the machine was asked %d times", now, box.asked())
	}
	if box.sets[0].KeepFreeBytes == 0 {
		t.Error("the machine was not told what has to stay free on its disk")
	}
	owner.fails(http.StatusConflict, "swap_file_exists", "POST", add, map[string]any{"sizeBytes": f.SuggestedBytes + 1<<20})

	m.Cut()
	for _, path := range []string{add, remove} {
		owner.fails(http.StatusServiceUnavailable, "node_unreachable", "POST", path, nil)
	}
	m.Connect()
	owner.waitNode("berlin", func(n nodeView) bool { return owner.swapOf("berlin").SwapFile != nil })
	if n := box.asked(); n != 1 {
		t.Errorf("what was asked while it was away came after all: %d", n)
	}
	owner.ok("POST", remove, nil, &now)
	if now.State != "none" || box.asked() != 2 || box.sets[1].On || box.sets[1].SpareBytes == 0 || len(noted) != 2 || noted[0] != "node.swap_file.remove" {
		t.Errorf("taken away: %+v, asked %v, noted %v", now, box.sets, noted)
	}

	// A machine can say anything.
	box.with(func() {
		box.file = &agentv1.SwapFile{Path: "/x\n\x1b[2J", Doing: "exploding", Device: "quantum", SizeBytes: 1 << 20, UsedBytes: math.MaxUint64, FreeBytes: math.MaxUint64, Problem: "who knows"}
	})
	if f = owner.swapOf("berlin").SwapFile; f == nil || f.State != "off" || f.Device != "" || f.UsedBytes > f.SizeBytes || strings.ContainsAny(f.Path, "\n\x1b") {
		t.Errorf("%+v", f)
	}

	// An agent that is older than swap files is told of, with the command that helps.
	old := newSwapBox()
	owner.node("oslo", func(m *nodetest.Machine) { m.Memory = old.memory })
	if f = owner.swapOf("oslo").SwapFile; f == nil || f.State != "blocked" || f.Command != "kild nodes update oslo" {
		t.Errorf("an older agent: %+v", f)
	}
	owner.fails(http.StatusConflict, "swap_file_blocked", "POST", "/v1/nodes/oslo/swap-file", nil)
}

// swappingService runs a service with a limit of 512 MiB on a node, which has more than that together with what it has in swap.
func (c *client) swappingService(m *nodetest.Machine, name string) {
	c.h.t.Helper()
	c.takes(m.Name)
	p := c.project("shop")
	id, _ := c.stageService(p.Environment.ID, name)
	env := "/v1/environments/" + p.Environment.ID
	c.ok("POST", env+"/changeset/changes", configChange(id, map[string]any{"memoryLimit": 512 << 20, "placement": map[string]any{"nodes": []string{m.ID}}}), nil)
	c.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	c.waitStatus(p.Environment.ID, id, func(s statusOut) bool { return s.State == "active" })
	conn, _ := m.Conn("container")
	ctr := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
	list, err := ctr.List(context.Background(), connect.NewRequest(&containerv1.ListRequest{}))
	if err != nil || len(list.Msg.Workloads) != 1 {
		c.h.t.Fatalf("on %s: %v %v", m.Name, list, err)
	}
	for range 100 {
		if _, err := ctr.Reclaim(context.Background(), connect.NewRequest(&containerv1.ReclaimRequest{Handle: list.Msg.Workloads[0].Handle, Bytes: 64 << 20})); err != nil {
			c.h.t.Fatal(err)
		}
	}
}

// TestSwapFileThatAServiceNeeds: swapoff brings everything back, and the kernel
// kills who then has more than its limit. So the service is named, and the file
// stays, until other swap has room for what is in it.
func TestSwapFileThatAServiceNeeds(t *testing.T) {
	h, owner, _ := viaHarness(t, withAgent) // its nodes can take services
	h.set("memory.pressure.check_interval", 1000)
	h.set("memory.pressure.step_interval", 1000)
	h.set("memory.pressure.refresh_interval", 1000)
	box := newSwapBox()
	box.file = &agentv1.SwapFile{Path: swapPath, On: true, SizeBytes: 8 << 30, UsedBytes: 2 << 30, Filesystem: "ext4", FreeBytes: 50 << 30}
	box.areas = []hostmem.SwapArea{{Name: swapPath, Kind: "file", SizeBytes: 8 << 30, UsedBytes: 2 << 30}}
	m := owner.node("berlin", box.join)
	owner.swappingService(m, "web")
	const remove = "/v1/nodes/berlin/swap-file/remove"
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if v := owner.swapOf("berlin"); v.Swap != nil && len(v.Swap.Services) == 1 && v.Swap.Services[0].NeedsSwap {
			break
		} else if time.Now().After(end) {
			raw, _ := io.ReadAll(owner.do("GET", "/v1/instance/memory?node=berlin", nil, nil).Body)
			t.Fatalf("nobody sees that it needs its swap: %s", raw)
		}
	}
	if p := owner.fails(http.StatusConflict, "swap_file_needed", "POST", remove, nil); !strings.Contains(p.Detail, "web") || box.asked() != 0 {
		t.Errorf("%s, and the machine was asked %d times", p.Detail, box.asked())
	}
	zram := hostmem.SwapArea{Name: "/dev/zram0", Kind: "zram", SizeBytes: 8 << 30, Device: "memory"}
	box.with(func() { box.areas = append(box.areas, zram) })
	owner.fails(http.StatusConflict, "swap_file_needed", "POST", remove, nil) // that is memory itself
	box.with(func() {
		box.areas = append(box.areas, hostmem.SwapArea{Name: "/dev/sda2", Kind: "partition", SizeBytes: 4 << 30})
	})
	owner.ok("POST", remove, nil, nil)
	if box.asked() != 1 {
		t.Errorf("the machine was asked %d times", box.asked())
	}
}

// TestSwapFileBeforeAnybodyLooked: right after Kild starts, or a node comes back,
// nobody knows yet what its services have in swap. Not known is not "nobody needs it".
func TestSwapFileBeforeAnybodyLooked(t *testing.T) {
	h, owner, _ := viaHarness(t, withAgent)          // its nodes can take services
	h.set("memory.pressure.check_interval", 600_000) // the next look is a while away
	box := newSwapBox()
	box.file = &agentv1.SwapFile{Path: swapPath, On: true, SizeBytes: 8 << 30, UsedBytes: 2 << 30, Filesystem: "ext4", FreeBytes: 50 << 30}
	box.areas = []hostmem.SwapArea{{Name: swapPath, Kind: "file", SizeBytes: 8 << 30, UsedBytes: 2 << 30}}
	m := owner.node("berlin", box.join)
	owner.swappingService(m, "web")
	if res := owner.do("POST", "/v1/nodes/berlin/swap-file/remove", nil, nil); res.StatusCode < 400 || box.asked() != 0 {
		t.Errorf("%d: the file goes, and the kernel kills web", res.StatusCode)
	}
}
