package hostmem

import (
	"fmt"
	"math"
	"slices"
	"time"
)

// State is how a machine is off for memory.
type State string

const (
	Fine  State = "fine"
	Tight State = "tight" // little room, but nobody waits for memory
	Short State = "short" // little room, and somebody waits or it is about to run out
)

// Rules are the lines the decision goes by (settings memory.pressure.*).
type Rules struct {
	LowPercent      int           // less room than this share of the memory is little; 0: room says nothing
	CriticalPercent int           // less than this, and the kernel kills next; 0: off
	CriticalBytes   uint64        // that is at least this, unless it is more than what counts as little: 2% of a small machine is next to nothing
	Reserve         uint64        // kept for Kild
	SomePercent     float64       // with little room: somebody waited for memory this much of the time; 0: off
	FullPercent     float64       // everybody waited this much of the time; 0: off
	Hold            time.Duration // how long the machine is short before a service sleeps
	HoldFast        time.Duration // the same when the room is used up within Hold: a build takes a lot for some seconds and gives it back
	StallHold       time.Duration // the same for waiting with room left
	Lookahead       time.Duration // memory and swap that are used up this soon at their present pace are as good as gone; 0: off
	SwapPercent     int           // how much of the swap that is left counts as room, by its speed (Swap.Percent)
	NoSwap          bool          // swap is the system's own business: go by the memory alone (D408)
}

// Window is how far back Decide looks, with a reading this often. Fewer than three show no pace.
func (r Rules) Window(every time.Duration) time.Duration {
	return max(time.Minute, r.Hold, r.StallHold, 3*every)
}

// Verdict is what the last readings say.
type Verdict struct {
	State     State
	Reason    string        // in words, "" when fine and there is nothing to say
	Room      uint64        // what programs can still get
	LineBytes uint64        // less than this is little
	Act       bool          // it lasted long enough for a service to sleep
	Critical  bool          // the kernel kills next: nothing gentler is tried first
	Left      time.Duration // when memory and swap are used up at their present pace; 0: that is not in sight
}

// Pace says when the ladder's next step is due: every reading is looked at, but a
// step needs time to show.
type Pace struct {
	rank int
	next time.Time
}

// Due reports whether to take a step now: when it got worse, else every so often,
// and sooner when memory runs out before that.
func (p *Pace) Due(now time.Time, v Verdict, every time.Duration) bool {
	rank := map[State]int{Tight: 1, Short: 2}[v.State]
	if v.Act {
		rank = 3
	}
	if v.Critical {
		rank = 4
	}
	worse := rank > p.rank
	p.rank = rank
	if (rank > 0 || v.Left > 0) && !worse && now.Before(p.next) {
		return false
	}
	if v.Left > 0 {
		every = min(every, max(v.Left/4, time.Second))
	}
	p.next = now.Add(every)
	return true
}

// Room is what programs can still get: what the kernel calls available and what
// ZFS gives back, less what is kept for Kild.
func (h HostMemory) Room(reserve uint64) uint64 {
	n := h.AvailableBytes + h.ARCBytes - min(h.ARCMinBytes, h.ARCBytes)
	return n - min(reserve, n)
}

// Free is all that can still be filled: room, with what is kept for Kild, and swap.
func (h HostMemory) Free() uint64 { return h.Room(0) + h.SwapFreeBytes }

// Useless is how much of the free swap nobody may use, when stuck of the programs'
// memory may not go there (cgroup.Stuck): 4 GiB of it look like room until the kernel kills.
func (h HostMemory) Useless(stuck uint64) uint64 {
	movable := h.AnonBytes - min(stuck, h.AnonBytes)
	return h.SwapFreeBytes - min(movable, h.SwapFreeBytes)
}

// UsableSwap is the free swap that somebody may use.
func (h HostMemory) UsableSwap() uint64 {
	return h.SwapFreeBytes - min(h.UselessBytes, h.SwapFreeBytes)
}

func share(total uint64, percent int) uint64 { return total / 100 * uint64(max(0, percent)) } //nolint:gosec // not negative

// Decide says whether the machine is short of memory, from its readings of the
// last Rules.Window, oldest first. Two signs together, as oomd combines its
// detectors: little room, and somebody who waits for memory or room that is about
// to run out. Little room alone is what a machine that is used well looks like.
// Waiting alone is not enough of a sign either: without swap nobody waits until
// the kernel kills (testdata/leak.json), so where the room is heading counts too.
//
// atLimit names a service that waits because of its own limit, "" when none
// does. Then waiting is its problem and not the machine's.
func Decide(hs []HostMemory, atLimit string, r Rules) Verdict {
	if len(hs) == 0 || hs[len(hs)-1].TotalBytes == 0 {
		return Verdict{State: Fine}
	}
	hs = slices.Clone(hs)
	for i := range hs { // the last one knows best how much is useless. That a change of it is no pace, but swap that fills up is
		hs[i].UselessBytes = hs[len(hs)-1].UselessBytes
		if hs[i].SwapFreeBytes = hs[i].UsableSwap(); r.NoSwap {
			hs[i].SwapFreeBytes = 0
		}
	}
	now := hs[len(hs)-1]
	line, critical := share(now.TotalBytes, r.LowPercent), share(now.TotalBytes, r.CriticalPercent)
	if critical > 0 {
		critical = max(critical, min(line, r.CriticalBytes))
	}
	room := func(h HostMemory) uint64 { return h.Room(r.Reserve) }
	little := func(h HostMemory) bool { return room(h) < line }
	full := func(h HostMemory) bool { return r.FullPercent > 0 && h.PSI && h.PressureFull >= r.FullPercent }
	v := Verdict{State: Fine, Room: room(now), LineBytes: line, Left: r.left(hs, now, critical)}
	has := fmt.Sprintf("%s of %s left", Size(v.Room), Size(now.TotalBytes))

	switch {
	// Free swap takes what the memory does not hold any more, unless that is gone in a moment too.
	case now.Room(0) < critical && (now.SwapFreeBytes < critical || v.Left > 0 && v.Left <= r.Hold):
		v.State, v.Act, v.Critical = Short, true, true
		v.Reason = "almost no memory is left (" + has + "), and the kernel would end a program next"
	case little(now):
		v.State, v.Reason = Tight, "little memory is left ("+has+"), but nothing waits for it"
		soon := v.Left > 0 && v.Left <= r.Lookahead
		why := r.pain(hs, now)
		if why != "" && atLimit != "" {
			why, v.Reason = "", "little memory is left ("+has+"), but only "+atLimit+" waits for it, which is at its own memory limit"
		}
		// While there is room in swap, some waiting is what moving there looks like. It helps until everybody waits, which nobody watches when FullPercent is off.
		if why != "" && r.FullPercent > 0 && v.Room+share(now.SwapFreeBytes, r.SwapPercent) >= line && !waits(hs, r.FullPercent, func(h HostMemory) float64 { return h.PressureFull }) {
			why, v.Reason = "", "little memory is left ("+has+"), and what services do not use moves to swap"
		}
		if why != "" || soon {
			// Both have to last: a machine that is used well has little room for days, and a short wait there is no reason to stop anybody.
			v.State, v.Act = Short, why != "" && lasted(hs, func(h HostMemory) bool { return little(h) && r.waited(h) }) >= r.Hold ||
				soon && lasted(hs, little) >= r.Hold || soon && v.Left <= r.Hold && lasted(hs, little) >= r.HoldFast
			if why == "" {
				why = "at this pace it is used up in " + v.Left.Round(time.Second).String()
			}
			v.Reason = "little memory is left (" + has + "), and " + why
		}
	case full(now) && atLimit != "":
		v.Reason = atLimit + " is at its own memory limit and waits for memory. The machine has room (" + has + ")"
	case full(now):
		v.State = Tight
		v.Reason = fmt.Sprintf("programs waited for memory %.0f%% of the last 10 s, although there is room (%s)", now.PressureFull, has)
		if lasted(hs, full) >= r.StallHold {
			v.State, v.Act = Short, true
		}
	}
	return v
}

// pain says what is wrong beside little room, "" when nothing is.
func (r Rules) pain(hs []HostMemory, now HostMemory) string {
	switch {
	case !now.PSI:
		return "this kernel does not say whether programs wait for memory. Start it with psi=1 to have Kild judge that"
	case waits(hs, r.SomePercent, func(h HostMemory) float64 { return h.PressureSome }), waits(hs, r.FullPercent, func(h HostMemory) float64 { return h.PressureFull }):
		return fmt.Sprintf("programs waited for memory %.0f%% of the last 10 s", now.PressureSome)
	}
	return ""
}

// waited says whether programs waited for memory in the 10 s before a reading. Without PSI nobody knows, so it may be.
func (r Rules) waited(h HostMemory) bool {
	return !h.PSI || r.SomePercent > 0 && h.PressureSome >= r.SomePercent || r.FullPercent > 0 && h.PressureFull >= r.FullPercent
}

// waits says whether programs wait now for at least line percent of the time; 0: never.
// The kernel's number is an average that fades over 10 s and more, so waiting that is
// over still shows in it (testdata/settles.json). What the last seconds added to it does not lag.
func waits(hs []HostMemory, line float64, avg func(HostMemory) float64) bool {
	now := hs[len(hs)-1]
	if line <= 0 || avg(now) < line {
		return false
	}
	was := hs[since(hs, 6*time.Second)]
	fade := math.Exp(-now.At.Sub(was.At).Seconds() / 10)
	return fade == 1 || (avg(now)-avg(was)*fade)/(1-fade) >= line
}

// left is when memory and swap are used up at their present pace, 0 when that is
// not in sight. They have to fall in both halves of the time that is looked at,
// so that one step down is no pace. The last quarter of a minute shows a sudden
// leak, the last minute a slow one, and each is at least three readings. What moves
// to swap changes nothing, as it is room on one side and swap on the other.
func (r Rules) left(hs []HostMemory, now HostMemory, critical uint64) (left time.Duration) {
	noise := now.TotalBytes / 500
	for _, d := range []time.Duration{time.Minute, 15 * time.Second} {
		from := min(since(hs, d), max(0, len(hs)-3))
		mid := from + (len(hs)-from)/2
		a, b, c := hs[from].Free(), hs[mid].Free(), now.Free()
		took := now.At.Sub(hs[from].At)
		if len(hs)-from < 3 || took <= 0 || a < b+noise || b < c+noise {
			continue
		}
		at := max(time.Nanosecond, time.Duration(float64(c-min(critical, c))/float64(a-c)*float64(took)))
		if left == 0 || at < left {
			left = at
		}
	}
	return left
}

// since is the first reading that is no older than d before the last.
func since(hs []HostMemory, d time.Duration) int {
	i, last := len(hs)-1, hs[len(hs)-1].At
	for i > 0 && last.Sub(hs[i-1].At) <= d {
		i--
	}
	return i
}

// lasted is for how long every reading up to now was so.
func lasted(hs []HostMemory, so func(HostMemory) bool) time.Duration {
	i := len(hs)
	for i > 0 && so(hs[i-1]) {
		i--
	}
	if i == len(hs) {
		return 0
	}
	return hs[len(hs)-1].At.Sub(hs[i].At)
}
