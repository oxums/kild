package placement

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/store"
)

const gib = 1 << 30

// three machines with plenty of room, in two regions.
func machines(change ...func([]Node)) []Node {
	ns := []Node{
		{ID: "nd_b", Name: "fra-2", Region: "eu", Arch: "amd64", MemoryFree: 6 * gib, MemoryTotal: 8 * gib},
		{ID: Server, Name: Server, Region: "eu", Arch: "amd64", MemoryFree: 6 * gib, MemoryTotal: 8 * gib},
		{ID: "nd_a", Name: "nyc-1", Region: "us", Arch: "amd64", MemoryFree: 6 * gib, MemoryTotal: 8 * gib},
	}
	for _, f := range change {
		f(ns)
	}
	return ns
}

func set(id string, f func(*Node)) func([]Node) {
	return func(ns []Node) {
		for i := range ns {
			if ns[i].ID == id {
				f(&ns[i])
			}
		}
	}
}

func where(cs []Choice) string {
	var out []string
	for _, c := range cs {
		n := c.Node
		if n == "" {
			n = "-"
		}
		out = append(out, n)
	}
	return strings.Join(out, " ")
}

func TestDecide(t *testing.T) {
	two := []Node{{ID: Server, Name: Server, Arch: "amd64", MemoryFree: -1}, {ID: "nd_a", Name: "a", Arch: "amd64", MemoryFree: -1}}
	for _, c := range []struct {
		name  string
		req   Request
		nodes []Node
		want  string
		says  string // part of the first choice's reason
	}{
		{"one machine takes all", Request{Replicas: 3}, two[:1], "server server server", "the only machine"},
		{"TestSpreadUneven", Request{Replicas: 3}, two, "server nd_a server", "No other replica"}, // 2 and 1
		{"no replicas", Request{}, two, "", ""},
		{"regions apart before machines", Request{Replicas: 3}, machines(), "server nd_a nd_b", ""},
		{"replicas per region", Request{Regions: map[string]int{"us": 1, "eu": 2}}, machines(), "server nd_b nd_a", ""},
		{"a region with nothing fit", Request{Regions: map[string]int{"us": 1}}, machines(set("nd_a", func(n *Node) { n.Out = "No new work" })), "-", "No machine in us"},
		{"only on these, by name", Request{Replicas: 2, Nodes: []string{"nyc-1"}}, machines(), "nd_a nd_a", "the only machine"},
		{"cordoned is left out", Request{Replicas: 2}, machines(set(Server, func(n *Node) { n.Out = "It takes no new work" })), "nd_a nd_b", ""},
		{"pack fills one machine", Request{Replicas: 3, Strategy: Pack, Wants: gib}, machines(set("nd_b", func(n *Node) { n.MemoryFree = 2 * gib })), "nd_b nd_b server", "fullest"},
		{"the fuller of two that are free of it", Request{Replicas: 1}, machines(set("nd_b", func(n *Node) { n.MemoryFree = 5 * gib })), "nd_b", ""},
		{"an image there is worth a little", Request{Replicas: 1, Locality: 0.1}, machines(set("nd_a", func(n *Node) { n.Image = true })), "nd_a", ""},
		{"but not a full machine", Request{Replicas: 1, Locality: 0.1}, machines(set("nd_a", func(n *Node) { n.Image = true }), set("nd_b", func(n *Node) { n.MemoryFree = 2 * gib })), "nd_b", ""},
		{"no room is no room", Request{Replicas: 1, Memory: 2 * gib, Reserve: gib}, machines(set(Server, func(n *Node) { n.MemoryFree = 2 * gib }), set("nd_b", func(n *Node) { n.MemoryFree = 2 * gib })), "nd_a", ""},
		{"a limit that does not fit is only a preference", Request{Replicas: 1, Wants: 20 * gib}, machines(), "server", ""},
		{"what one takes the next does not have", Request{Replicas: 4, Memory: 3 * gib, Reserve: gib}, machines(), "server nd_a nd_b -", ""},
		{"unknown memory is no reason against", Request{Replicas: 1, Memory: 100 * gib}, two[:1], "server", ""},
		{"the volume's machine, cordoned or not", Request{Replicas: 1, Pin: "nd_b", Memory: 100 * gib}, machines(set("nd_b", func(n *Node) { n.Out = "It takes no new work" })), "nd_b", "Its volume is on fra-2"},
		{"the volume's machine is gone", Request{Replicas: 1, Pin: "nd_b"}, machines(set("nd_b", func(n *Node) { n.Out, n.Gone = "Unreachable since 14:02", true })), "-", "fra-2: unreachable since 14:02"},
		{"a machine it had stays, whatever happened", Request{Replicas: 2, Kept: map[int]string{0: "nd_b"}}, machines(set("nd_b", func(n *Node) { n.Out = "Unreachable" })), "nd_b nd_a", "runs there already"},
		{"only the lost one is placed", Request{Replicas: 3, Kept: map[int]string{0: Server, 2: "nd_a"}, Only: []int{1}}, machines(), "nd_b", ""},
		{"a kept one counts for the others", Request{Replicas: 2, Kept: map[int]string{1: Server}, Only: []int{0}}, machines(), "nd_a", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := fmt.Sprint(c.nodes)
			got := Decide(c.req, c.nodes)
			if where(got) != c.want {
				t.Fatalf("got %q, want %q: %+v", where(got), c.want, got)
			}
			if c.says != "" && !strings.Contains(got[0].Why.Reason, c.says) {
				t.Fatalf("reason %q does not say %q", got[0].Why.Reason, c.says)
			}
			if fmt.Sprint(c.nodes) != before {
				t.Fatal("it changed the machines it was given")
			}
			// Another order of the same machines is the same answer.
			turned := append(append([]Node{}, c.nodes[len(c.nodes)/2:]...), c.nodes[:len(c.nodes)/2]...)
			if again := Decide(c.req, turned); !reflect.DeepEqual(again, got) {
				t.Fatalf("the order of the machines changed the answer: %q", where(again))
			}
			for _, x := range got {
				if x.Why.Reason == "" || x.Why.Looked == nil {
					t.Fatalf("no reason for %+v", x)
				}
			}
		})
	}
}

// TestNoNodeFits (edge 1): it waits, and says for every machine why not.
func TestNoNodeFits(t *testing.T) {
	nodes := machines(set(Server, func(n *Node) { n.MemoryFree = gib }), set("nd_a", func(n *Node) { n.Out = "It takes no new work" }), set("nd_b", func(n *Node) { n.Lacks = "It runs no component called gvisor" }))
	c := Decide(Request{Replicas: 1, Memory: 2 * gib}, nodes)[0]
	if c.Node != "" || len(c.Why.Looked) != 3 {
		t.Fatalf("%+v", c)
	}
	for _, want := range []string{"server: not enough memory", "nyc-1: it takes no new work", "fra-2: it runs no component called gvisor", "starts by itself"} {
		if !strings.Contains(c.Why.Reason, want) {
			t.Errorf("%q does not say %q", c.Why.Reason, want)
		}
	}
	set(Server, func(n *Node) { n.MemoryFree = 4 * gib })(nodes) // room again
	if c = Decide(Request{Replicas: 1, Memory: 2 * gib}, nodes)[0]; c.Node != Server {
		t.Fatalf("it still waits: %+v", c)
	}
}

// TestPlacementArchitecture (edge 8): native machines first, the server
// emulates where that is on, and so does another one.
func TestPlacementArchitecture(t *testing.T) {
	nodes := machines(set("nd_a", func(n *Node) { n.Arch = "arm64" }))
	if got := where(Decide(Request{Replicas: 2, Arch: "arm64", Emulate: true}, nodes)); got != "nd_a nd_a" {
		t.Fatalf("arm64 with a machine for it: %s", got)
	}
	set("nd_a", func(n *Node) { n.Out = "It takes no new work" })(nodes)
	if got := where(Decide(Request{Replicas: 1, Arch: "arm64", Emulate: true}, nodes)); got != "-" {
		t.Fatalf("it waits for the machine that can: %s", got)
	}
	if got := where(Decide(Request{Replicas: 2, Arch: "riscv64", Emulate: true}, nodes)); got != "server server" {
		t.Fatalf("where nothing can, the server's backend says what is missing: %s", got)
	}
	set(Server, func(n *Node) { n.Emulates = []string{"arm64"} })(nodes)
	if got := where(Decide(Request{Replicas: 2, Arch: "arm64", Emulate: true}, nodes)); got != "server server" {
		t.Fatalf("without one the server emulates: %s", got)
	}
	set(Server, func(n *Node) { n.Emulates = nil })(nodes)
	set("nd_b", func(n *Node) { n.Emulates = []string{"arm64"} })(nodes) // turned on there (D391)
	if got := where(Decide(Request{Replicas: 2, Arch: "arm64", Emulate: true}, nodes)); got != "nd_b nd_b" {
		t.Fatalf("a node that emulates takes it: %s", got)
	}
	set("nd_a", func(n *Node) { n.Out = "" })(nodes)
	if got := where(Decide(Request{Replicas: 2, Arch: "arm64", Emulate: true}, nodes)); got != "nd_a nd_a" {
		t.Fatalf("a machine of that processor still goes first: %s", got)
	}
	set("nd_a", func(n *Node) { n.Out = "It takes no new work" })(nodes)
	set("nd_b", func(n *Node) { n.Emulates = nil })(nodes)
	c := Decide(Request{Replicas: 1, Arch: "arm64"}, nodes)[0]
	if c.Node != "" || !strings.Contains(c.Why.Reason, "no amd64 image: the service is built for arm64") {
		t.Fatalf("%+v", c)
	}
}

// TestPlacementNamesArch: a riscv64 machine joins, and the reason it gets no x86-64 service names both architectures.
func TestPlacementNamesArch(t *testing.T) {
	nodes := machines(set("nd_a", func(n *Node) { n.Arch = "riscv64" }), set("nd_b", func(n *Node) { n.Arch = "riscv64" }))
	c := Decide(Request{Replicas: 1, Arch: "amd64"}, nodes)[0]
	if c.Node != Server {
		t.Fatalf("%+v", c)
	}
	for _, l := range c.Why.Looked {
		if l.Node != Server && l.Reason != "No riscv64 image: the service is built for amd64" {
			t.Errorf("%s: %q", l.Name, l.Reason)
		}
	}
}

func TestReplace(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	health := map[string]Health{"up": {}, "short": {Gone: true, Since: now.Add(-time.Minute)}, "long": {Gone: true, Since: now.Add(-10 * time.Minute)}, "gone": {Gone: true, Removed: true}, "ahead": {Gone: true, Since: now.Add(time.Hour)}}
	row := func(dep string, i int, node string) store.Placement {
		return store.Placement{Workload: fmt.Sprintf("%s-%d", dep, i), DeploymentID: dep, Replica: i, Node: node}
	}
	bound := row("db", 0, "long")
	bound.Bound = true
	cron := row("cron", -1, "long")
	rows := []store.Placement{row("a", 0, "up"), row("a", 1, "long"), row("b", 0, "long"), row("c", 0, "short"), row("c", 1, ""), row("d", 0, "gone"), row("e", 0, "ahead"), bound, cron}
	isBound := func(p store.Placement) bool { return p.Bound }
	due, next := Replace(now, rows, health, isBound, Policy{After: 5 * time.Minute})
	var got []string
	for _, r := range due {
		got = append(got, r.Workload)
	}
	// Services with nothing left come first; a volume, a cron run and a machine that was away for a minute never.
	if s := strings.Join(got, " "); s != "b-0 c-1 d-0 a-1" {
		t.Fatalf("due: %s", s)
	}
	if want := now.Add(4 * time.Minute); !next.Equal(want) {
		t.Fatalf("next look %s, want %s", next, want)
	}
	due, next = Replace(now, rows, health, isBound, Policy{After: 5 * time.Minute, AtOnce: 2})
	if len(due) != 2 || !next.Equal(now) {
		t.Fatalf("a dead machine became a rush: %d, %s", len(due), next)
	}
}

func TestEvener(t *testing.T) {
	for _, c := range []struct {
		now, next map[string]int
		want      bool
	}{
		{map[string]int{"a": 2, "b": 1}, map[string]int{"a": 1, "b": 2}, false}, // 3 on 2 machines is as even as it gets
		{map[string]int{"a": 2}, map[string]int{"a": 1, "b": 1}, true},
		{map[string]int{"a": 1}, map[string]int{"b": 1}, false},
		{map[string]int{"a": 3}, map[string]int{"a": 3}, false}, // the other machine has no room for one
		{map[string]int{"a": 3, "b": 0}, map[string]int{"a": 2, "b": 1}, true},
	} {
		if got := Evener(c.next, c.now); got != c.want {
			t.Errorf("%v to %v: %v", c.now, c.next, got)
		}
	}
}
