package nodes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/buildhost"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// What a machine is for, and whether it can build images (D413, docs/36
// `buildnodes`). A machine that builds sees the source and the build secrets of
// what it builds, so no machine does until somebody says so: one that joined
// before there was a choice is for services alone.

// What a machine is for.
const (
	RoleBoth     = "services_and_builds"
	RoleServices = "services"
	RoleBuilds   = "builds"
	RoleNone     = "none" // the server's own machine, when both of its settings are off
)

// Roles are what a machine can be made for.
var Roles = []string{RoleBoth, RoleServices, RoleBuilds}

func checkRole(role string) error {
	if slices.Contains(Roles, role) {
		return nil
	}
	return problem(422, "invalid", "Not a role", fmt.Sprintf("%q is nothing a machine can be for. Use services_and_builds, services or builds", Clean(role, 40)))
}

// Builds says whether a machine that was made for this role may build.
func Builds(role string) bool { return role == RoleBoth || role == RoleBuilds }

// WorkBuild is the kind of Work that a build is. It goes on elsewhere when the
// machine is lost, and nothing of it stays there.
const WorkBuild = "build"

const onlyBuilds = "It only builds images"

func (r *record) role() string { return cmp.Or(r.Role, RoleServices) }

// building is what a machine last said about building images.
type building struct {
	code, detail string // of the trouble (core/buildhost); "", when it can
	free         uint64 // bytes where builds are
}

func buildingOf(b *nodev1.NodeBuilds) *building {
	if b == nil {
		return nil // an agent from before there were builds
	}
	return &building{code: Clean(b.Problem, 32), detail: Clean(b.Detail, 600), free: min(b.DiskFree, math.MaxInt64)}
}

// buildCheck is whether images can be built on a machine. Callers hold Service.mu.
func (m *member) buildCheck() Check {
	c := Check{Step: "builds", Name: "Builds images"}
	switch b := m.builds; {
	case b == nil && m.usage == nil:
		c.Detail = "It has not said yet"
	case b == nil:
		c.Detail = "Its agent is older and does not know builds yet"
		c.Fix, c.Command = "What runs there stays. Update it", "kild nodes update "+m.rec.Name
	case b.code == "":
		c.OK = true
	default:
		return BuildTrouble(b.code, b.detail, m.rec.Name)
	}
	return c
}

// lookAtBuilds has a machine that may build try now whether it can. By itself it
// does so now and then, while it cannot (agent.builds.check_interval).
func (s *Service) lookAtBuilds(ctx context.Context, m *member) {
	s.mu.Lock()
	var t *tunnel
	if i := slices.IndexFunc(m.conns, (*tunnel).live); i >= 0 && Builds(m.rec.role()) {
		t = m.conns[i]
	}
	s.mu.Unlock()
	if t == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, dur(s.cfg, SetCheckTimeout))
	defer cancel()
	req := s.heartbeat(m, t)
	req.CheckBuilds = true
	if res, err := t.pulse.Heartbeat(ctx, connect.NewRequest(req)); err == nil { // else the next one says how it is
		s.alive(m, t, res.Msg)
	}
}

// BuildTrouble is what stands in the way of builds on a machine, by the code
// (core/buildhost) it says. The words are this server's. Its own are the detail
// and never a fix.
func BuildTrouble(code, detail, node string) Check {
	c := Check{Step: "builds", Name: "Builds images"}
	switch code {
	case buildhost.Checking:
		c.Detail = "Its agent is looking whether it can"
	case buildhost.NotLinux:
		c.Detail = "Builds need Linux, and this machine runs something else"
		c.Fix = "Build on another machine"
	case buildhost.NoRoot:
		c.Detail = "The kild agent does not run as root there, and only root can keep builds apart from the machine and from each other"
		c.Fix, c.Command = "Run it as the system service that the installer sets up", "sudo systemctl enable --now kild-agent"
	case buildhost.NoCgroups:
		c.Detail = "Builds are held to a part of the machine with cgroup v2, which its agent cannot use: " + cmp.Or(detail, "it did not say why")
		c.Fix = "Start that machine with cgroup v2: add systemd.unified_cgroup_hierarchy=1 to its kernel command line. In a container (LXC, Docker), allow nesting. Then restart it"
	case buildhost.NoNamespaces:
		c.Detail = "Its kernel refuses the namespaces that keep a build apart from the machine: " + cmp.Or(detail, "it did not say why")
		c.Fix = "In a container (LXC, Docker), allow nesting on the machine around it. Elsewhere, allow them there"
		c.Command = "echo 'user.max_user_namespaces = 65536' | sudo tee /etc/sysctl.d/90-kild-builds.conf && sudo sysctl --system && sudo systemctl restart kild-agent"
	default:
		c.Detail = node + " could not build and did not say why"
		if detail != "" {
			c.Detail = "It says: " + detail
		}
		c.Fix, c.Command = "Look at its agent's log on that machine", "sudo journalctl -u kild-agent -n 100 --no-pager"
	}
	return c
}

// Words are all of a check that failed as one text.
func (c Check) Words() string {
	out := c.Detail
	if c.Fix != "" {
		out = sentence(out) + " " + c.Fix
	}
	if c.Command != "" {
		out += ": " + c.Command
	}
	return out
}

// BuildPlace is a machine as the choice of where to build sees it.
type BuildPlace struct {
	ID, Name, Arch, Role string
	Out                  string // why no build can start there now, whatever it is for; "": it can
	Away                 bool   // it may come back by itself
	Slow                 bool   // it is connected over HTTP
	CPUCores, CPUFree    float64
	MemoryTotal          int64 // negative: it never said
	MemoryFree           int64
	DiskFree             uint64
}

// ErrNotYet says that the nodes are still being read from the database, in the first moments of a server.
var ErrNotYet = errors.New("the nodes are still being read from the database")

// BuildPlaces are the machines that joined, oldest first. While they are not
// known it fails: with ErrNotYet, or for good, when they could not be read.
func (s *Service) BuildPlaces() ([]BuildPlace, error) {
	ids := s.ids()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]BuildPlace, 0, len(ids))
	for _, id := range ids {
		m := s.members[id]
		if m == nil || m.rec.ConnectedAt.IsZero() {
			continue
		}
		p := BuildPlace{ID: id, Name: m.rec.Name, Arch: m.rec.Facts.Arch, Role: m.rec.role(), Slow: m.rec.HTTPS, MemoryTotal: -1, MemoryFree: -1}
		if u := m.usage; u != nil {
			p.CPUFree = max(0, u.CPUCores-u.Load)
			p.CPUCores, p.MemoryTotal, p.MemoryFree = u.CPUCores, int64(u.MemoryTotal), int64(u.MemoryAvailable) //nolint:gosec // UsageOf keeps them below
		}
		if m.builds != nil {
			p.DiskFree = m.builds.free
		}
		switch st, why := s.seen(m); {
		case st == StateUnreachable, !s.connected(m):
			p.Out, p.Away = "It is unreachable", true
		case st != StateReady && st != StateNotReady: // what it lacks for services is no matter here
			p.Out = "It is " + stateWord(st)
			if why != "" {
				p.Out += ": " + why
			}
		default:
			if c := m.buildCheck(); !c.OK {
				p.Out, p.Away = c.Words(), m.builds != nil && m.builds.code == buildhost.Checking || m.usage == nil
			}
		}
		out = append(out, p)
	}
	if err := s.notLoaded(); err != nil || s.loaded {
		return out, err
	}
	return nil, ErrNotYet
}

// ForServices reports whether any machine that joined is for more than builds.
// With none, everything but builds is as with a single machine.
func (s *Service) ForServices() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.members {
		if m.rec.role() != RoleBuilds {
			return true
		}
	}
	return false
}

// CarriesAs reports whether ports of services would go through a machine that is for role.
func (s *Service) CarriesAs(id, role string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.members[id]
	if m == nil {
		return false
	}
	r := m.rec
	r.Role = role
	return r.carries()
}

// SetRole changes what a machine is for. What runs there stays where it is: a
// service goes elsewhere with its next deployment, a build ends as it would have.
func (s *Service) SetRole(ctx context.Context, ref, role string) error {
	if err := checkRole(role); err != nil {
		return err
	}
	m, err := s.find(ref)
	if err != nil {
		return err
	}
	was := ""
	if err := s.update(ctx, m.id, func(r *record) error { was, r.Role = r.role(), role; return nil }); err != nil || was == role {
		return err
	}
	s.audit(ctx, "node.role", m.id, s.Name(m.id), map[string]string{"from": was, "to": role})
	s.mu.Lock()
	base := s.ctx
	again := false
	switch {
	case role == RoleBuilds:
		m.checks, m.problem = nil, "" // they are about what services need
	case was == RoleBuilds: // and nobody looked at that meanwhile
		m.checkedAt, again = time.Time{}, s.connected(m)
	}
	s.mu.Unlock()
	s.changed(m.id)
	if again {
		go s.keepChecking(base, m)
	}
	return nil
}
