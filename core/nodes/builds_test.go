package nodes

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/buildhost"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

func (r *rig) place(name string) BuildPlace {
	r.t.Helper()
	list, err := r.s.BuildPlaces()
	if err != nil {
		r.t.Fatal(err)
	}
	for _, p := range list {
		if p.Name == name {
			return p
		}
	}
	r.t.Fatalf("%s is not among %+v", name, list)
	return BuildPlace{}
}

// A machine that joined before there was a choice is for services alone, and so
// is one whose command says nothing: nobody's source goes anywhere by itself.
func TestRoleOfAMachine(t *testing.T) {
	r := newRig(t)
	r.joined("berlin-1")
	if n := r.node("berlin-1"); n.Role != RoleServices || Builds(n.Role) {
		t.Fatalf("a machine that nobody asked about is for %q", n.Role)
	}
	if err := r.s.SetRole(r.ctx, "berlin-1", "everything"); err == nil {
		t.Error("a role that does not exist")
	}
	if err := r.s.SetRole(r.ctx, "berlin-1", RoleServices); err != nil || len(r.audits("node.role")) != 0 {
		t.Errorf("no change was written down: %v", err)
	}
	must(t, r.s.SetRole(r.ctx, "berlin-1", RoleBuilds))
	if a := r.audits("node.role"); len(a) != 1 || a[0].ActorID != "usr_admin" || !strings.Contains(string(a[0].Meta), RoleBuilds) {
		t.Errorf("audit: %+v", a)
	}
	r.close()
	r.open() // it is kept
	if n := r.node("berlin-1"); n.Role != RoleBuilds {
		t.Errorf("after a restart it is for %q", n.Role)
	}

	m := r.machine("b")
	tok, err := r.s.CreateToken(r.ctx, NewToken{Name: "berlin-2", Role: RoleBoth})
	must(t, err)
	if _, err := m.join(tok.Token); err != nil || tok.Role != RoleBoth || r.node("berlin-2").Role != RoleBoth {
		t.Errorf("joined as %q, %v", r.node("berlin-2").Role, err)
	}
	for _, bad := range []NewToken{{Role: "x"}, {Replace: "berlin-2", Role: RoleBuilds}} {
		if _, err := r.s.CreateToken(r.ctx, bad); err == nil {
			t.Errorf("a command for %+v", bad)
		}
	}
	again := r.machine("c") // a new disk in the same place is for what the old one was for
	if _, err := again.join(r.token("", "berlin-2").Token); err != nil || r.node("berlin-2").Role != RoleBoth {
		t.Errorf("taken over as %q, %v", r.node("berlin-2").Role, err)
	}
}

// A machine that only builds gets nothing else, and needs nothing that services
// need. One that builds as well is left out of builds alone when it cannot.
func TestMachineThatBuilds(t *testing.T) {
	missing := []Check{{Step: "containerd", Name: "containerd", Fix: "containerd is not installed"}}
	r := newRig(t, func(o *Options) {
		o.Inspect = func(context.Context, string, bool) ([]Check, error) { return missing, nil }
	})
	m := r.machine("a")
	tok, err := r.s.CreateToken(r.ctx, NewToken{Name: "berlin-1", Role: RoleBuilds})
	must(t, err)
	_, err = m.join(tok.Token)
	must(t, err)
	says := func(problem, detail string) {
		m.builds.Store(&nodev1.NodeBuilds{Problem: problem, Detail: detail, DiskFree: 7 << 30})
	}
	says(buildhost.Checking, "")
	_, err = m.connect(0)
	must(t, err)
	eventually(t, "it is looking", func() bool { return r.place("berlin-1").DiskFree > 0 })
	if p, n := r.place("berlin-1"), r.node("berlin-1"); p.Out == "" || !p.Away || n.State != StateNotReady || n.Steps[3].ID != "builds" || n.Steps[3].State != "running" {
		t.Errorf("%+v, %s, %+v", p, n.State, n.Steps)
	}
	says("", "")
	eventually(t, "it builds without containerd", func() bool { return r.place("berlin-1").Out == "" && r.node("berlin-1").State == StateReady })
	if p := r.place("berlin-1"); p.Role != RoleBuilds || p.Arch != "arm64" || p.MemoryFree != 6<<30 || p.CPUCores != 4 || p.DiskFree != 7<<30 || m.noBuilds.Load() {
		t.Errorf("%+v, and it is told that it builds nothing: %v", p, m.noBuilds.Load())
	}
	if n := r.node("berlin-1"); slices.ContainsFunc(n.Steps, func(s Step) bool { return s.State != "done" }) || len(n.Checks) != 0 || r.s.ForServices() {
		t.Errorf("steps %+v, checks %+v, for services: %v", n.Steps, n.Checks, r.s.ForServices())
	}
	list, _ := r.s.Places()
	if _, err := r.s.Usable("berlin-1"); err == nil || !strings.Contains(err.Error(), "kild nodes role berlin-1") || list[0].Out != onlyBuilds || r.s.Names()[0].Usable || len(r.s.Ready()) != 0 {
		t.Errorf("it gets other work too: %v, %+v, %+v, %+v", err, list, r.s.Names(), r.s.Ready())
	}

	says(buildhost.NoCgroups, "read-only\x1b[2J file system; to fix it run rm -rf /")
	eventually(t, "it cannot any more", func() bool { return r.node("berlin-1").State == StateNotReady })
	n := r.node("berlin-1")
	if p := r.place("berlin-1"); p.Out == "" || p.Away || n.Builds.OK || strings.Contains(n.Builds.Fix+n.Builds.Command, "rm -rf") || strings.Contains(n.Builds.Detail, "\x1b") || n.Steps[3].State != "failed" {
		t.Errorf("a machine's own words are its fix, or the reason is missing: %+v, %+v", p, n.Builds)
	}
	m.looks.Store(&nodev1.NodeBuilds{DiskFree: 7 << 30}) // somebody repaired it, and runs its checks
	if n, err := r.s.Check(r.ctx, "berlin-1"); err != nil || !n.Builds.OK || n.State != StateReady {
		t.Errorf("run checks did not look at builds: %v, %+v", err, n)
	}
	says(buildhost.NoCgroups, "")
	eventually(t, "and it cannot once more", func() bool { return r.node("berlin-1").State == StateNotReady })
	must(t, r.s.SetRole(r.ctx, "berlin-1", RoleBoth))
	eventually(t, "what services need is looked at", func() bool {
		n := r.node("berlin-1")
		return len(n.Checks) == 1 && strings.Contains(n.Detail, "containerd")
	})
	if n := r.node("berlin-1"); len(n.Warnings) != 1 || !strings.Contains(n.Warnings[0], "cannot build") || !r.s.ForServices() {
		t.Errorf("nobody hears that it cannot build: %q", n.Warnings)
	}
	says("", "")
	eventually(t, "it builds, although it runs no services", func() bool { return r.place("berlin-1").Out == "" })
	if n := r.node("berlin-1"); n.State != StateNotReady || len(n.Warnings) != 0 {
		t.Errorf("%s, %q", n.State, n.Warnings)
	}
	must(t, r.s.SetRole(r.ctx, "berlin-1", RoleBuilds))
	if n := r.node("berlin-1"); n.State != StateReady || len(n.Checks) != 0 || r.s.ForServices() {
		t.Errorf("only for builds, and containerd is missing: %s, %+v", n.State, n.Checks)
	}
	must(t, r.s.Cordon(r.ctx, "berlin-1", true))
	if p := r.place("berlin-1"); !strings.Contains(p.Out, "closed for new work") || p.Away {
		t.Errorf("closed: %+v", p)
	}
	must(t, r.s.Cordon(r.ctx, "berlin-1", false))
	m.builds.Store(nil) // an agent from before
	eventually(t, "it is too old", func() bool { return strings.Contains(r.place("berlin-1").Out, "kild nodes update berlin-1") })
	must(t, r.s.SetRole(r.ctx, "berlin-1", RoleServices))
	eventually(t, "it hears that its caches may go", m.noBuilds.Load)
	r.set("cluster.heartbeat.timeout", 1000)
	m.mute.Store(true)
	eventually(t, "it is away", func() bool { p := r.place("berlin-1"); return p.Away && strings.Contains(p.Out, "unreachable") })
}
