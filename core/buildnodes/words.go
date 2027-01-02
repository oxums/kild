package buildnodes

import (
	"cmp"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/buildhost"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/registry"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// The words for what a machine says by a code, and what to do about it. All are
// this server's: a machine that was taken over must not tell anybody what to run.

func size(n uint64) string { return strings.Replace(humanize.IBytes(n), ".0 ", " ", 1) }

// sentence ends s with one full stop.
func sentence(s string) string { return strings.TrimRight(s, ". ") + "." }

func message(err error) string {
	if ce := new(connect.Error); errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// named is what a machine is called inside a sentence.
func named(name string) string {
	if name == placement.Server {
		return "the server"
	}
	return name
}

// building names the machine and its processor, or the one it emulates.
func building(name, arch, want string) string {
	if arch == want {
		return "Building on " + named(name) + " (" + placement.ArchTitle(arch) + ")"
	}
	return "Building on " + named(name) + " (for " + placement.ArchTitle(want) + ", emulated)"
}

// problemOf is the machine's own trouble in an error, nil when it says it is the build's.
func problemOf(err error) *builderv1.BuildProblem {
	ce := new(connect.Error)
	if !errors.As(err, &ce) {
		return nil
	}
	for _, d := range ce.Details() {
		if v, derr := d.Value(); derr == nil {
			if p, ok := v.(*builderv1.BuildProblem); ok {
				return p
			}
		}
	}
	return nil
}

// itsLog is where to look for more. A machine's own words come after it, so
// that what they tell anybody to do cannot look like Kild's advice.
const itsLog = "The agent's log on that machine has more (sudo journalctl -u kild-agent -n 100). It says: "

// why is what is wrong with the machine when that is the reason of err, and ""
// when it is the build itself: no other machine would do better with that.
func (t *try) why(err error) string {
	cfg := t.m.o.Config
	need := uint64(setMinDisk.Get(cfg, config.Instance)) //nolint:gosec // bounded by config
	if p := problemOf(err); p != nil {
		detail := nodes.Clean(p.Detail, mostError)
		switch p.Code {
		case buildhost.Gone:
			return "Its agent was started again during the build, or it did not hear from the server for too long, so the build is gone there"
		case buildhost.Busy:
			return "It has other builds already, as many as it may (build.nodes.concurrency)"
		case buildhost.LowDisk:
			t.m.mu.Lock()
			t.m.full[t.place.ID] = fullDisk{need, t.m.place(t.place.ID).DiskFree}
			t.m.mu.Unlock()
			return fmt.Sprintf("Its disk is too full: %s free, and a build needs %s (build.nodes.min_free_disk). Kild deleted its build caches there already. Free some more space on it", size(p.FreeBytes), size(need))
		case buildhost.DiskFull:
			return fmt.Sprintf("Its disk ran full during the build: %s left, and Kild ends a build at half of %s (build.nodes.min_free_disk). Free some space on it", size(p.FreeBytes), size(need))
		case buildhost.NoStart:
			return "BuildKit or the builder did not work there. " + itsLog + cmp.Or(detail, "nothing")
		case buildhost.Stopped:
			return "Its agent was stopped during the build"
		case buildhost.NoServer:
			return "Its connection to the server broke while it fetched the source or sent the image"
		}
		return nodes.BuildTrouble(p.Code, detail, t.place.Name).Words()
	}
	var away *nodes.Unreachable
	switch code := connect.CodeOf(err); {
	case code == connect.CodeNotFound && errors.As(err, &away):
		return "It was removed from Kild"
	case code == connect.CodeUnimplemented:
		return "Its agent is older and does not know builds yet. Update it: kild nodes update " + t.place.Name
	case code == connect.CodeResourceExhausted:
		return "It sent a message of more than " + size(buildhost.MostMessage) + ", which Kild's builders never do. Look at who works on it, and update its agent: kild nodes update " + t.place.Name
	case code == connect.CodeUnavailable:
		return "Its agent could not start the build. " + itsLog + cmp.Or(nodes.Clean(message(err), mostError), "nothing")
	case code == connect.CodeCanceled:
		return "It ended the build, and nobody here asked for that"
	case strings.Contains(message(err), registry.RefHost(cfg)+"/") && !buildhost.OfCommand(message(err)):
		return "The build starts from an image in Kild's own registry, which only the server can read"
	}
	return ""
}

// killed is why a build ran out of memory, and what to do.
func (t *try) killed(l build.Limits, u *builderv1.BuildUsage) string {
	cfg := t.m.o.Config
	total := uint64(max(0, t.place.MemoryTotal))
	if u.OverLimit && l.Memory.Value > 0 {
		return l.OutOfMemory(cfg, total)
	}
	p := t.percent(setMemory)
	how := "Build on a bigger machine, or make the build use less, such as with fewer parallel jobs"
	if p < 90 {
		how = fmt.Sprintf("Give them more, for example with kild config set %s %d, let fewer builds run at the same time (build.nodes.concurrency), or make the build use less", setMemory.Key, min(p+20, 90))
	}
	return fmt.Sprintf("The build ran out of memory, and the kernel ended one of its processes. All builds on %s together may use %d%% of its %s (%s), so that whatever else runs there keeps the rest. %s", t.place.Name, p, size(total), setMemory.Key, how)
}

// notTaken is why an image that a machine sent is not the one that was asked for.
func notTaken(err error) string {
	if e := new(registry.WrongProcessor); errors.As(err, &e) {
		return e.Error() + ". If the last FROM of the Dockerfile has --platform, remove it there, or pick that processor for the service in its settings"
	}
	return err.Error()
}

// nothing is the error of a build that no machine took: every machine with its
// reason, and the way out.
func (m *Manager) nothing(j *Job, c Choice) error {
	cfg := m.o.Config
	text := "Nothing was built. "
	if c.Soon {
		text = fmt.Sprintf("Nothing was built: Kild waited %s for a machine (build.nodes.wait). ", setWait.Get(cfg, config.Instance))
	}
	text += sentence(c.Why.Reason)
	if j.On != "" {
		return &Nothing{text + " To build it, redeploy the service, and its build list picks a machine, or choose another one with Build elsewhere"}
	}
	fits := func(arch string) bool { return arch == j.arch() || j.Emulate }
	var out []string
	places, _ := m.o.Machines.BuildPlaces()
	if l := c.List; l.ID != "" && !l.Everyone {
		could := slices.ContainsFunc(places, func(p nodes.BuildPlace) bool {
			return j.Stays == "" && nodes.Builds(p.Role) && p.Out == "" && fits(p.Arch) && !l.has(p.ID)
		})
		server := SetUseServer.Get(cfg, config.Instance) && fits(runtime.GOARCH) && !l.has(placement.Server)
		if could || server {
			out = append(out, fmt.Sprintf("add a fallback to the build list %s: kild builds edit %s --add-fallback %s", l.Name, l.ID, map[bool]string{true: "<machine>", false: placement.Server}[could]))
		}
	}
	other := false // a machine that builds, for another processor
	for _, p := range places {
		if j.Stays == "" && !nodes.Builds(p.Role) && fits(p.Arch) && (len(out) == 0 || c.List.has(p.ID)) {
			out = append(out, "let a node build too: kild nodes role "+p.Name+" both")
		}
		other = other || nodes.Builds(p.Role) && !fits(p.Arch)
	}
	if !SetUseServer.Get(cfg, config.Instance) {
		if fits(runtime.GOARCH) {
			out = append(out, "let the server build: kild config set "+SetUseServer.Key+" true")
		}
	} else {
		other = other || !fits(runtime.GOARCH)
	}
	if other {
		out = append(out, "let machines build for other processors: kild config set build.nodes.emulate true")
	}
	if len(out) > 0 {
		text += " To build it, " + strings.Join(out, ", or ")
	}
	return &Nothing{text}
}

// capital starts a sentence with s. Names of nodes stay as they are.
func capital(s string) string {
	if s == named(placement.Server) {
		return "The server"
	}
	return s
}
