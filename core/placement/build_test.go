package placement

import (
	"slices"
	"strings"
	"testing"
)

func TestDecideBuild(t *testing.T) {
	server := func(arch string) BuildMachine {
		return BuildMachine{ID: Server, Name: "server", Arch: arch, MemoryFree: 100 << 20}
	}
	node := func(id, arch string, change ...func(*BuildMachine)) BuildMachine {
		m := BuildMachine{ID: "nd_" + id, Name: id, Arch: arch, AtOnce: 1, MemoryFree: 4 << 30}
		for _, f := range change {
			f(&m)
		}
		return m
	}
	only := func(m *BuildMachine) { m.Only = true }
	running := func(n int) func(*BuildMachine) { return func(m *BuildMachine) { m.Running = n } }
	out := func(why string, soon bool) func(*BuildMachine) {
		return func(m *BuildMachine) { m.Out, m.Soon = why, soon }
	}
	free := func(b int64) func(*BuildMachine) { return func(m *BuildMachine) { m.MemoryFree = b } }
	off := server("arm64")
	off.Out = "Builds are kept off the server (build.nodes.use_server)"
	arm := BuildRequest{Arch: "arm64", Emulate: true, Memory: 512 << 20}
	with := func(f func(*BuildRequest)) BuildRequest { r := arm; f(&r); return r }

	for _, c := range []struct {
		name     string
		req      BuildRequest
		machines []BuildMachine
		want     string // "" with busy or soon, or neither: it fails
		emulated bool
		says     []string
	}{
		{"one machine, as ever, also when its memory is nearly full", arm, []BuildMachine{server("arm64")}, Server, false, []string{"only machine"}},
		{"the owner's case: production on the ARM server, an x64 machine for builds", arm, []BuildMachine{server("arm64"), node("b", "amd64", only)}, "nd_b", true, []string{"there for builds", "server keeps its power"}},
		{"production on an ARM node that runs services only, an x64 server, an x64 machine for builds", arm,
			[]BuildMachine{server("amd64"), node("a", "arm64", out("It is for services only", false)), node("b", "amd64", only)}, "nd_b", true, []string{"there for builds", "for services only"}},
		{"a node for ARM services does not make the server's own builds slow", with(func(r *BuildRequest) { r.Arch = "amd64" }), []BuildMachine{server("amd64"), node("a", "arm64")}, Server, false, []string{"several times slower", "x86-64"}},
		{"and builds what it runs itself", arm, []BuildMachine{server("amd64"), node("a", "arm64")}, "nd_a", false, []string{"ARM64", "would build emulated"}},
		{"machines of one kind: not on the server", arm, []BuildMachine{server("arm64"), node("a", "arm64")}, "nd_a", false, []string{"keeps its power"}},
		{"one that only builds before one with services", arm, []BuildMachine{node("a", "arm64", free(8<<30)), node("b", "arm64", only)}, "nd_b", false, []string{"runs services too"}},
		{"the one with a free place", arm, []BuildMachine{node("a", "arm64", only, running(1)), node("b", "arm64")}, "nd_b", false, []string{"has 1 build already"}},
		{"the one with fewer builds", arm, []BuildMachine{node("a", "arm64", running(2), func(m *BuildMachine) { m.AtOnce = 4 }), node("b", "arm64", running(1), func(m *BuildMachine) { m.AtOnce = 4 })}, "nd_b", false, []string{"has 2 builds already"}},
		{"the one with more free memory", arm, []BuildMachine{node("a", "arm64"), node("b", "arm64", free(8<<30))}, "nd_b", false, []string{"Less of its memory"}},
		{"nothing between them", arm, []BuildMachine{node("b", "arm64"), node("a", "arm64")}, "nd_a", false, []string{"As good"}},
		{"a busy machine is waited for, and the server is no way around it", arm, []BuildMachine{server("arm64"), node("a", "arm64", running(1))}, "busy", false, []string{"Next: it has 1 build now"}},
		{"one that is away is not waited for while another can", arm, []BuildMachine{server("arm64"), node("a", "arm64", out("It is unreachable", true))}, Server, false, []string{"It is unreachable", "only machine"}},
		{"nor one without memory", arm, []BuildMachine{server("arm64"), node("a", "arm64", free(1<<20))}, Server, false, []string{"less free memory than a build needs: 512 MiB"}},
		{"nobody can, and one may in a moment", arm, []BuildMachine{off, node("a", "arm64", out("It is unreachable", true))}, "soon", false, []string{"server: builds are kept off the server", "a: it is unreachable"}},
		{"nobody may", arm, []BuildMachine{off, node("a", "arm64", out("It is for services only", false))}, "", false, []string{"No machine can build it"}},
		{"emulation is off", with(func(r *BuildRequest) { r.Emulate = false }), []BuildMachine{server("amd64"), node("b", "amd64", only)}, "", false, []string{"build.nodes.emulate"}},
		{"the next one after one that failed", with(func(r *BuildRequest) { r.Tried = map[string]string{"nd_a": "Its disk is full"} }), []BuildMachine{server("arm64"), node("a", "arm64"), node("b", "arm64")}, "nd_b", false, []string{"It was tried: its disk is full"}},
		{"and each once", with(func(r *BuildRequest) { r.Tried = map[string]string{"nd_a": "Its disk is full", Server: "It is gone"} }), []BuildMachine{server("arm64"), node("a", "arm64")}, "", false, []string{"a: it was tried: its disk is full"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := DecideBuild(c.req, c.machines)
			where := got.Node
			if got.Busy {
				where += "busy"
			}
			if got.Soon {
				where += "soon"
			}
			all := got.Why.Reason
			for _, l := range got.Why.Looked {
				all += "\n" + l.Name + " " + l.Reason
				if l.Reason == "" {
					t.Errorf("no reason for %s", l.Name)
				}
			}
			if where != c.want || got.Emulated != c.emulated || len(got.Why.Looked) != len(c.machines) {
				t.Errorf("%q, emulated %v, want %q\n%s", where, got.Emulated, c.want, all)
			}
			if got.Busy != (got.Next != "") {
				t.Errorf("busy %v, and the next one is %q", got.Busy, got.Next)
			}
			for _, s := range c.says {
				if !strings.Contains(all, s) {
					t.Errorf("it does not say %q:\n%s", s, all)
				}
			}
			slices.Reverse(c.machines)
			if again := DecideBuild(c.req, c.machines); again.Node != got.Node || again.Why.Reason != got.Why.Reason {
				t.Errorf("the order they are given in counts: %+v", again)
			}
		})
	}
	// A build that waits says why, again whenever that is something new.
	full := func(b int64) string {
		return DecideBuild(arm, []BuildMachine{off, node("a", "arm64", free(b))}).Why.Reason
	}
	if full(1<<20) != full(2<<20) {
		t.Errorf("a new reason with every number: %s, then %s", full(1<<20), full(2<<20))
	}
}
