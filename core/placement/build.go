package placement

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// BuildMachine is a machine as the choice of where to build sees it (D414).
type BuildMachine struct {
	ID, Name, Arch string
	Only           bool   // it is for builds alone
	Out            string // why it builds nothing now; "": it may
	Soon           bool   // Out may be over in a moment, so waiting makes sense
	Short          bool   // Out is that it has too little memory now
	Running        int    // builds it has now, those it was just picked for included
	AtOnce         int    // builds it may have; 0: it has a queue of its own
	MemoryFree     int64  // negative: unknown
	CPUFree        float64
	Warm           float64 // what its build cache is worth for this service, 0 to 1
}

// BuildRequest is an image that has to be built.
type BuildRequest struct {
	Arch    string            // GOARCH the image is for
	Emulate bool              // machines of other processors may build it, several times slower
	Memory  int64             // free memory a build needs to start
	Tried   map[string]string // machines that did not manage it, and why: each gets one try
	List    BuildList
	On      string // the machine somebody chose for this build. No other takes it, whatever the list says
}

// BuildChoice is where an image is built. Node is "" while no machine takes it.
type BuildChoice struct {
	Node     string
	Emulated bool
	Busy     bool   // the machines for it have other builds: it waits for them, and goes to no worse one
	Next     string // while Busy: the machine that is next
	Soon     bool   // none can now, and one may in a moment
	Why      Why
}

// DecideBuild picks the machine that builds an image: from the pool of its list, by
// its strategy, and when none of the pool can, the first fallback that can. A machine
// that is only busy is no reason to go on: the build waits for it.
//
// The list everybody starts with spares the server: machines of the image's processor
// first, and the server after the other machines, so that it keeps its power for what
// it runs.
//
//  1. a node of that processor, one that only builds before one with services
//  2. a node that only builds, emulated: that is what somebody has it for
//  3. the server, when it has that processor
//  4. a node with services, emulated
//  5. the server, emulated
//
// The same input gives the same answer. Two builds that start together do not
// meet on one machine because whoever asks counts the first as running.
func DecideBuild(r BuildRequest, machines []BuildMachine) BuildChoice {
	machines = slices.Clone(machines)
	slices.SortStableFunc(machines, func(a, b BuildMachine) int { // the order they are shown in
		return cmp.Or(btoi(b.ID == Server)-btoi(a.ID == Server), cmp.Compare(a.ID, b.ID))
	})
	if r.On != "" {
		r.List = BuildList{}
	}
	c := BuildChoice{Why: Why{Looked: []Look{}}}
	var fits []*BuildMachine
	for i := range machines {
		m := &machines[i]
		why, soon := r.against(m)
		c.Why.Looked = append(c.Why.Looked, Look{Node: m.ID, Name: cmp.Or(m.Name, m.ID), OK: why == "", Reason: why})
		if c.Soon = c.Soon || soon; why == "" {
			fits = append(fits, m)
		}
	}
	if len(fits) == 0 {
		c.Why.Reason = "No machine can build it. " + reasons(c.Why.Looked)
		if r.On != "" {
			c.Why.Reason = "The machine that was chosen for this build is gone"
			if i := slices.IndexFunc(machines, func(m BuildMachine) bool { return m.ID == r.On }); i >= 0 {
				c.Why.Reason = machines[i].start() + " was chosen for this build. " + c.Why.Looked[i].Reason
			}
		}
		return c
	}
	stages := r.List.stages(fits)
	at := slices.IndexFunc(stages, func(s []*BuildMachine) bool { return len(s) > 0 })
	group := stages[at]
	best, from, passed := r.pick(group)
	c.Soon, c.Busy = false, busy(best)
	if c.Emulated = best.Arch != r.Arch; c.Busy {
		c.Next = best.ID
	} else {
		c.Node = best.ID
	}
	for i := range c.Why.Looked {
		l := &c.Why.Looked[i]
		j := slices.IndexFunc(fits, func(m *BuildMachine) bool { return m.ID == l.Node })
		switch {
		case j < 0:
		case fits[j] != best:
			l.Reason = r.lost(fits[j], best, group)
		case c.Busy:
			limit := "build.nodes.concurrency"
			if best.ID == Server {
				limit = "Parallel builds in the settings of its builder"
			}
			l.Reason = fmt.Sprintf("Next: it has %s now, as many as it may (%s)", builds(best.Running), limit)
		default:
			l.Reason = "Picked"
		}
	}
	c.Why.Reason = r.because(best, len(fits), from, passed)
	return c
}

func busy(m *BuildMachine) bool { return m.AtOnce > 0 && m.Running >= m.AtOnce }

func builds(n int) string {
	if n == 1 {
		return "1 build"
	}
	return fmt.Sprintf("%d builds", n)
}

// against is why a machine cannot build it, "" when it can, and whether that may change by itself.
func (r *BuildRequest) against(m *BuildMachine) (why string, soon bool) {
	tried, was := r.Tried[m.ID]
	// It is waited for anyway, and its builds are what its memory went to: no reason for a fallback.
	full := busy(m) && (r.On != "" || r.List.Made())
	switch {
	case r.On != "" && m.ID != r.On:
		return "Another machine was chosen for this build", false
	case was:
		return "It was tried: " + lowerFirst(tried), false
	case !r.List.inPool(m.ID) && !slices.Contains(r.List.Fallbacks, m.ID):
		return "It is not in the build list " + r.List.Name, false
	case m.Out != "" && (!m.Short || !full):
		return m.Out, m.Soon
	case m.Arch != r.Arch && !r.Emulate:
		return fmt.Sprintf("It is %s, the image is for %s, and building for other processors is off (build.nodes.emulate)", ArchTitle(m.Arch), ArchTitle(r.Arch)), false
	case m.ID != Server && m.MemoryFree >= 0 && m.MemoryFree < r.Memory && !full:
		// How much it has changes all the time, and a build that waits writes down every new reason.
		return fmt.Sprintf("It has less free memory than a build needs: %s (build.nodes.min_free_memory)", size(r.Memory)), true
	}
	return "", false
}

// class is the place of a machine in the order above.
func (r *BuildRequest) class(m *BuildMachine) int {
	switch right := m.Arch == r.Arch; {
	case right && m.ID != Server:
		return 1
	case m.Only:
		return 2
	case right:
		return 3
	case m.ID != Server:
		return 4
	}
	return 5
}

func (r *BuildRequest) compare(a, b *BuildMachine) int {
	return cmp.Or(
		r.class(a)-r.class(b),
		btoi(busy(a))-btoi(busy(b)),
		btoi(b.Only)-btoi(a.Only),
		a.Running-b.Running,
		cmp.Compare(b.MemoryFree, a.MemoryFree),
	)
}

// start is its name at the start of a sentence.
func (m *BuildMachine) start() string {
	if m.ID == Server {
		return "The server"
	}
	return m.named()
}

// named is its name inside a sentence.
func (m *BuildMachine) named() string {
	if m.ID == Server {
		return "the server"
	}
	return cmp.Or(m.Name, m.ID)
}

func (r *BuildRequest) because(m *BuildMachine, of int, from []*BuildMachine, passed *BuildMachine) string {
	name := m.start()
	switch {
	case r.On != "":
		return name + " was chosen for this build."
	case of == 1 && !r.List.inPool(m.ID):
		return "No machine of the pool can build it, so the fallback " + cmp.Or(m.Name, m.ID) + " does."
	case of == 1:
		return name + " is the only machine that can build it."
	case !r.List.inPool(m.ID):
		return "No machine before the fallback " + cmp.Or(m.Name, m.ID) + " can build it."
	case r.List.strategy() != BuildSpare:
		return r.chosen(m, from, passed)
	case m.Arch == r.Arch && m.ID == Server:
		return "The server has the image's processor, " + ArchTitle(r.Arch) + "."
	case m.Arch == r.Arch:
		return name + " has the image's processor, " + ArchTitle(r.Arch) + "."
	case m.Only:
		return name + " is there for builds, so the server keeps its power for what it runs."
	}
	if r.List.Some {
		return "No machine of the pool that can build it has the image's processor, " + ArchTitle(r.Arch) + "."
	}
	return "No machine that may build has the image's processor, " + ArchTitle(r.Arch) + "."
}

// lost is why a machine that could have built it was not the one.
func (r *BuildRequest) lost(m, best *BuildMachine, group []*BuildMachine) string {
	switch {
	case slices.Contains(r.List.Fallbacks, m.ID):
		return r.List.fallback(m.ID)
	case r.List.strategy() != BuildSpare:
		return r.behind(m, best, group)
	case m.Arch != r.Arch && best.Arch == r.Arch:
		return "It would build emulated, several times slower"
	case m.ID == Server:
		return "Another machine builds, so the server keeps its power for what it runs"
	case r.class(m) != r.class(best):
		return "It runs services too"
	case busy(m) && !busy(best), m.Running > best.Running:
		return "It has " + builds(m.Running) + " already"
	case best.Only && !m.Only:
		return "It runs services too"
	case m.MemoryFree < best.MemoryFree:
		return "Less of its memory is free"
	}
	return "As good; the older machine is taken"
}

// reasons names every machine with what stands in its way.
func reasons(looked []Look) string {
	parts := make([]string, 0, len(looked))
	for _, l := range looked {
		parts = append(parts, l.Name+": "+lowerFirst(strings.TrimRight(l.Reason, ". ")))
	}
	return strings.Join(parts, ". ") + "."
}

// ArchTitle is what people call a processor (GOARCH).
func ArchTitle(arch string) string {
	switch arch {
	case "amd64":
		return "x86-64"
	case "arm64":
		return "ARM64"
	}
	return arch
}
