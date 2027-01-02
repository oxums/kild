package placement

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/dustin/go-humanize"
	"github.com/dustin/go-humanize/english"
)

// How the next machine of a pool is picked.
const (
	BuildSpare = "spare_server" // the image's processor first, the server last
	BuildAuto  = "auto"         // what is free, the build cache and the processor together
	BuildRoom  = "resources"    // the most free memory and processor
	BuildTurns = "round_robin"  // one after the other
)

// BuildStrategies are all of them, in the order they are offered.
var BuildStrategies = []string{BuildAuto, BuildRoom, BuildTurns, BuildSpare}

// BuildList says which machines build, and in which order (D493). The zero value
// is the list everybody starts with: every machine that may build, and the server
// last, so that it keeps its power for what it runs.
type BuildList struct {
	Name      string
	Some      bool     // only the machines of Pool share the builds. false: every one that may build
	Pool      []string // ids
	Strategy  string   // "": BuildSpare
	Fallbacks []string // ids, in order: each only when none before it can
	Last      string   // BuildTurns: who had the turn before
	// What each part counts with BuildAuto.
	Resources, Cache, Processor float64
}

func (l *BuildList) strategy() string { return cmp.Or(l.Strategy, BuildSpare) }

func (l *BuildList) inPool(id string) bool {
	return !slices.Contains(l.Fallbacks, id) && (!l.Some || slices.Contains(l.Pool, id))
}

// stages are the machines that can build it, in groups: the pool, then each fallback.
func (l *BuildList) stages(fits []*BuildMachine) (out [][]*BuildMachine) {
	var pool []*BuildMachine
	for _, m := range fits {
		if l.inPool(m.ID) {
			pool = append(pool, m)
		}
	}
	if l.Some { // the order of the list is the order of the turns
		slices.SortStableFunc(pool, func(a, b *BuildMachine) int { return slices.Index(l.Pool, a.ID) - slices.Index(l.Pool, b.ID) })
	}
	out = append(out, pool)
	for _, id := range l.Fallbacks {
		if i := slices.IndexFunc(fits, func(m *BuildMachine) bool { return m.ID == id }); i >= 0 {
			out = append(out, fits[i:i+1])
		}
	}
	return out
}

// pick is the machine of a group that builds next. One that has other builds gives
// way only to one that is as fast: a build waits rather than being emulated.
func (r *BuildRequest) pick(of []*BuildMachine) *BuildMachine {
	best := r.first(of)
	if busy(best) {
		var idle []*BuildMachine
		for _, m := range of {
			if !busy(m) && (m.Arch == r.Arch || best.Arch != r.Arch) {
				idle = append(idle, m)
			}
		}
		if len(idle) > 0 && r.List.strategy() != BuildSpare { // that one has its classes
			best = r.first(idle)
		}
	}
	return best
}

func (r *BuildRequest) first(of []*BuildMachine) *BuildMachine {
	switch r.List.strategy() {
	case BuildTurns:
		ids := r.turns(of)
		i := slices.Index(ids, r.List.Last)
		for range ids { // whose turn is next may not be able to
			i = (i + 1) % len(ids)
			if j := slices.IndexFunc(of, func(m *BuildMachine) bool { return m.ID == ids[i] }); j >= 0 {
				return of[j]
			}
		}
		return of[0]
	case BuildRoom, BuildAuto:
		most := mostFree(of)
		return slices.MinFunc(of, func(a, b *BuildMachine) int {
			return cmp.Or(cmp.Compare(r.score(b, most), r.score(a, most)), a.Running-b.Running) // the older one when they are as good
		})
	}
	return slices.MinFunc(of, r.compare)
}

// turns is the order of the turns. The last one keeps its place in it also while it can build nothing.
func (r *BuildRequest) turns(of []*BuildMachine) []string {
	if r.List.Some {
		return r.List.Pool
	}
	ids := make([]string, 0, len(of)+1)
	for _, m := range of {
		ids = append(ids, m.ID)
	}
	if !slices.Contains(ids, r.List.Last) && r.List.Last != "" {
		ids = append(ids, r.List.Last)
	}
	slices.SortFunc(ids, func(a, b string) int { return cmp.Or(btoi(b == Server)-btoi(a == Server), cmp.Compare(a, b)) })
	return ids
}

// room is what is free on a machine: in real amounts, shared with the builds it
// has, as one that was just picked has taken nothing yet.
func (m *BuildMachine) room() (memory, cpu float64) {
	n := float64(1 + m.Running)
	return max(0, float64(m.MemoryFree)) / n, max(0, m.CPUFree) / n
}

func mostFree(of []*BuildMachine) (most [2]float64) {
	for _, m := range of {
		memory, cpu := m.room()
		most[0], most[1] = max(most[0], memory), max(most[1], cpu)
	}
	return most
}

// free is a machine's part of the most that one of its group has free, 0 to 1:
// the only way to add gigabytes and processors.
func (m *BuildMachine) free(most [2]float64) float64 {
	memory, cpu := m.room()
	return (memory/max(most[0], 1) + cpu/max(most[1], 0.01)) / 2
}

func (r *BuildRequest) score(m *BuildMachine, most [2]float64) float64 {
	if r.List.strategy() == BuildRoom {
		return m.free(most)
	}
	l, right := r.List, 0.0
	if m.Arch == r.Arch {
		right = 1
	}
	all := l.Resources + l.Cache + l.Processor
	if all <= 0 {
		return m.free(most)
	}
	return (l.Resources*m.free(most) + l.Cache*m.Warm + l.Processor*right) / all
}

// chosen is why best was picked from its group, for the two strategies that weigh and for turns.
func (r *BuildRequest) chosen(best *BuildMachine, of []*BuildMachine) string {
	name := best.start()
	if r.List.strategy() == BuildTurns {
		if best.ID == Server {
			name = "the server"
		}
		return "It is the turn of " + name + "."
	}
	var has []string
	if most := mostFree(of); best.free(most) >= slices.MaxFunc(of, func(a, b *BuildMachine) int { return cmp.Compare(a.free(most), b.free(most)) }).free(most) {
		has = append(has, "the most free memory and processor")
	}
	if r.List.strategy() == BuildAuto {
		if best.Warm > 0 && r.List.Cache > 0 {
			has = append(has, "the build cache of this service")
		}
		if best.Arch == r.Arch && slices.ContainsFunc(of, func(m *BuildMachine) bool { return m.Arch != r.Arch }) {
			has = append(has, "the image's processor, "+ArchTitle(r.Arch))
		}
	}
	if len(has) == 0 {
		return name + " is the best of its pool, all together."
	}
	return name + " has " + english.WordSeries(has, "and") + "."
}

// behind is why m was not picked from the group of best.
func (r *BuildRequest) behind(m, best *BuildMachine, of []*BuildMachine) string {
	most := mostFree(of)
	switch {
	case busy(m) && !busy(best):
		return "It has " + builds(m.Running) + " already, as many as it may"
	case r.List.strategy() == BuildTurns:
		return "It is not its turn"
	case r.List.strategy() == BuildRoom:
		return "Less of its memory and processor is free"
	case m.Arch != r.Arch && best.Arch == r.Arch:
		return "It would build emulated, several times slower"
	case r.List.Cache > 0 && m.Warm < best.Warm:
		return "Its build cache of this service is older, or there is none"
	case m.free(most) < best.free(most):
		return "Less of its memory and processor is free"
	}
	return "As good; the other is taken"
}

// fallback words the place of a machine behind the pool.
func (l *BuildList) fallback(id string) string {
	return fmt.Sprintf("It is the %s fallback, for when no machine before it can build", humanize.Ordinal(1+slices.Index(l.Fallbacks, id)))
}

// Names of machines that a list has and nobody knows any more.
func (l *BuildList) Gone(known func(id string) bool) (ids []string) {
	for _, id := range slices.Concat(l.Pool, l.Fallbacks) {
		if !known(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// StrategyTitle is what people call a strategy.
func StrategyTitle(s string) string {
	switch s {
	case BuildAuto:
		return "Auto"
	case BuildRoom:
		return "More resources available"
	case BuildTurns:
		return "Round robin"
	case BuildSpare, "":
		return "Spare the server"
	}
	return strings.ReplaceAll(s, "_", " ")
}
