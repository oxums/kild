package hostmem

import (
	"slices"
	"time"
)

// Quiet moments (D467). What can wait, such as moving the memory of paused services to
// swap, waits for a moment when the disk and the processor have less to do than usual.
//
// Usual is what this machine itself was like: the middle one of all minutes of the last
// days. So half of the time is no quiet time, a machine that always works a little is not
// kept waiting for one that never comes, and an hour that is busy every night stays a busy
// one. (Averages would not do: one backup moves them for days.) Nothing of it is kept when
// Kild starts again, since what starts a machine or Kild also changes what it does.

// QuietRules are the lines (memory.quiet.*).
type QuietRules struct {
	For    time.Duration // how long it has to be quiet
	Learn  time.Duration // how much has to be known before anything counts as usual
	Memory time.Duration // how far back that goes
	Margin float64       // this much over the usual is still quiet, percent
	Max    float64       // more is never quiet
}

// keeps is how many spells of For are remembered.
func (r QuietRules) keeps() int { return max(1, int(r.Memory/max(r.For, time.Second))) }

// Busy is how busy one thing is, from a counter of how long somebody waited for it (Waits).
type Busy struct {
	at     time.Time
	was    time.Duration
	last   spell
	recent []spell // the last ones that count, together at least QuietRules.For
	filled spell   // the next minute
	usual  []float32
	middle float64
}

type spell struct{ took, busy time.Duration }

func (s spell) percent() float64 {
	return 100 * float64(s.busy) / float64(max(s.took, 1))
}

// Add takes a reading. own: Kild itself kept it busy since the last one, which says nothing about the others.
func (b *Busy) Add(at time.Time, n time.Duration, own bool, r QuietRules) {
	if n < b.was || b.at.IsZero() { // the machine started again
		*b = Busy{at: at, was: n}
		return
	}
	s := spell{took: at.Sub(b.at)}
	s.busy = min(n-b.was, s.took) // many requests at once count as one
	b.at, b.was = at, n
	if own || s.took <= 0 || s.took > r.For { // nobody looked for a while
		return
	}
	b.last = s
	b.recent = append(b.recent, s)
	for b.sum().took-b.recent[0].took >= r.For {
		b.recent = b.recent[1:]
	}
	b.filled = spell{b.filled.took + s.took, b.filled.busy + s.busy}
	if b.filled.took < r.For {
		return
	}
	b.usual = append(b.usual, float32(b.filled.percent()))
	b.usual = b.usual[max(0, len(b.usual)-r.keeps()):]
	b.filled = spell{}
	sorted := slices.Sorted(slices.Values(b.usual))
	b.middle = float64(sorted[len(sorted)/2])
}

func (b *Busy) sum() (all spell) {
	for _, s := range b.recent {
		all.took += s.took
		all.busy += s.busy
	}
	return all
}

// Known says whether there ever was a reading of it.
func (b *Busy) Known() bool { return !b.at.IsZero() }

// Learning is how much longer it takes until it is known what is usual.
func (b *Busy) Learning(r QuietRules) time.Duration {
	return max(0, min(r.Learn, time.Duration(r.keeps())*r.For)-time.Duration(len(b.usual))*r.For)
}

// Quiet says whether it has been no busier than usual for long enough, and how busy it was and usually is, percent.
func (b *Busy) Quiet(r QuietRules) (yes bool, now, usual float64) {
	all := b.sum()
	now = all.percent()
	return b.Learning(r) == 0 && all.took >= r.For && now <= min(b.middle+r.Margin, r.Max) && b.last.percent() <= r.Max, now, b.middle
}

// PaysOff says whether a service that has been paused for this long is likely to stay so for more, by
// how long it was before. Nobody knows of one that never was paused for that long, and then it does:
// waiting costs the memory, and a wrong guess only what one wake takes longer.
func PaysOff(before []time.Duration, now, more time.Duration) bool {
	longer, enough := 0, 0
	for _, d := range before {
		if d >= now {
			longer++
			if d >= now+more {
				enough++
			}
		}
	}
	return longer == 0 || 2*enough >= longer
}
