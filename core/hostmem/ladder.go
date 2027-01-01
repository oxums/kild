package hostmem

import (
	"cmp"
	"slices"
	"time"
)

// Service is a running service as the ladder sees it, or one that sleeps and is only paused.
type Service struct {
	ID, Name   string
	Class      int       // its place in memory.pressure.order; below 0: it never sleeps
	Gain       uint64    // what comes free when it stops: its own and shared memory that is not in swap
	Swap       uint64    // what of its own is in swap
	Keep       uint64    // what of it is protected from being taken back
	Preview    bool      // in a PR environment
	Wakes      bool      // the next request starts it again
	Quiet      bool      // it gets no requests now
	Elsewhere  bool      // it also runs on another machine, and would stop there too
	Pushed     bool      // low priority, or over its soft limit: more than its cold memory may be taken
	Fixed      bool      // nothing is taken back from it: a database, where what comes back from disk is a slow query, or its backend cannot
	AtLimit    bool      // it has all the memory it may have
	Stall      float64   // it waited for memory this much of the last 10 s, percent
	Refaults   uint64    // bytes that were taken from it and that it needed again, since it started
	SpareUntil time.Time // it was put to sleep for this not long ago, and somebody woke it
	Woke       time.Time // when that was
	Paused     time.Time // it sleeps, and stands still since then with all of its memory. Its Class is below 0
}

// AtLimit is the service that waits for memory because of its own limit, nil
// when there is none, or when another one waits too.
func AtLimit(svcs []Service, r Rules) (at *Service) {
	waits := cmp.Or(r.SomePercent, r.FullPercent)
	for i, s := range svcs {
		switch {
		case waits <= 0 || s.Stall < waits:
		case !s.AtLimit:
			return nil
		default:
			at = &svcs[i]
		}
	}
	return at
}

// Do is what the ladder wants done now.
type Do struct {
	Reclaim []string // services to take a step of memory from
	Harder  bool     // it is more than their cold memory
	Stop    []string // services to stop that are only paused while they sleep
	Sandbox bool     // pause one that nobody uses
	Sleep   *Service // put this one to sleep
	Tell    bool     // no sleep would help: tell people
	Outside bool     // since what takes the memory may not sleep
}

// Plan are the lines the ladder goes by.
type Plan struct {
	MinGain    uint64        // a sleep that frees less does not help, unless it ends a leak
	Cooldown   time.Duration // between two sleeps
	Critical   time.Duration // the same on the critical line, once the last one is done
	Outside    time.Duration // how long one sleep has to do when what grows may not sleep
	Every      time.Duration // between two looks at the services
	Step       uint64        // what is taken from a service at a time; 0: nothing
	StallLimit float64       // no more is taken from one that waited this much, percent
}

// Means is what there is to be gentle with, and how good the numbers are.
type Means struct {
	SwapFree  uint64    // that services may use
	Keep      bool      // nothing is taken back from anybody
	NoSwap    bool      // swap is the system's own business, so what comes free there is no room (Rules.NoSwap)
	Sandboxes bool      // one runs that nobody uses
	At        time.Time // when the services were measured
	Free      uint64    // what the machine had then (HostMemory.Free)
	Part      bool      // some of them did not answer then
}

// Ladder is what to do about a machine that is short, gentlest first (D418): take
// back cold memory, stop what is paused while it sleeps, take more than cold
// memory, pause a sandbox nobody uses, and only then put a service to sleep. Each
// step is followed by a new reading, and the next one comes only while it is still short.
type Ladder struct {
	short  time.Time // when the machine last was
	rung   int       // what was tried since it got short
	held   bool      // a sleep already waited for a sandbox to show
	told   bool      // people, since then
	toldAt time.Time
	pick   pick       // the last sleep
	was    pick       // the one before
	stop   pick       // the last ones that were paused and had to stop
	seen   []sighting // of the last minute, and at least three
}

type pick struct {
	at    time.Time
	who   string
	done  bool      // it sleeps, and is not only on its way
	alone time.Time // the last one because of something that may not sleep itself
}

type sighting struct {
	at   time.Time
	free uint64
	part bool
	svcs map[string]Service
}

// Slept says that a service sleeps now, and its memory is on its way back.
func (l *Ladder) Slept(id string, now time.Time) {
	for _, p := range []*pick{&l.pick, &l.was} { // one that stops slowly may not be the last any more
		if p.who == id {
			p.at, p.done = now, true
		}
	}
}

// Failed takes a sleep back: that service could not be put to sleep.
func (l *Ladder) Failed(id string) {
	switch id {
	case l.pick.who:
		l.pick = l.was
	case l.was.who:
		l.was.done = true
	}
}

// Stopped says that those of the last Do.Stop are done, whether they stopped or not.
func (l *Ladder) Stopped(now time.Time) { l.stop.at, l.stop.done = now, true }

// Next says what to do about v. svcs are the services that run now; none are
// needed while the machine is fine, and while its memory gets less they show who takes it.
func (l *Ladder) Next(now time.Time, v Verdict, svcs []Service, m Means, p Plan) (do Do) {
	l.see(now, svcs, m, p)
	if v.State == Short {
		l.short = now
	} else if now.Sub(l.short) >= p.Cooldown { // not at once: it can go back and forth for a while
		l.rung, l.told, l.held = 0, false, false
	}
	switch v.State {
	case Fine:
		return do
	case Tight:
		do.Reclaim = l.cold(svcs, m, p, false)
		return do
	}
	if !v.Critical && l.rung == 0 { // the critical line leaves no time for steps
		l.rung++
		if do.Reclaim = l.cold(svcs, m, p, false); len(do.Reclaim) > 0 && !v.Act {
			return do
		}
	}
	if now.Before(l.stop.at) || !l.stop.done && now.Sub(l.stop.at) < p.Cooldown {
		return do // what they free does not show in this reading yet
	}
	if do.Stop = paused(svcs, v, m, p); len(do.Stop) > 0 {
		l.stop = pick{at: now}
		return do
	}
	tried := len(do.Reclaim) > 0
	for !v.Critical && l.rung < 3 {
		switch l.rung {
		case 1:
			if more := l.cold(svcs, m, p, true); len(more) > 0 {
				do.Reclaim, do.Harder = more, true
			}
		case 2:
			do.Sandbox = m.Sandboxes
			l.held = l.held || do.Sandbox
		}
		l.rung++
		tried = tried || len(do.Reclaim) > 0 || do.Sandbox
		if tried && !v.Act {
			return do
		}
	}
	if tried { // it is late, so all of them went at once. The next reading says whether that was enough
		return do
	}
	do.Sandbox = m.Sandboxes && !v.Critical // there can be more of them
	cooldown := p.Cooldown
	if v.Critical && l.pick.done {
		cooldown = min(cooldown, p.Critical) // it stopped, and that was not enough
	}
	if v.Act && now.Sub(l.pick.at) >= cooldown {
		if do.Sandbox && !l.held && (v.Left == 0 || v.Left > p.Every) { // that one first, but no service waits for a whole row of them
			l.held = true
			return do
		}
		if do.Sleep, do.Outside = l.victim(now, svcs, p); do.Sleep != nil {
			l.held = false
			return do
		}
		if !l.told && now.Sub(l.toldAt) >= p.Outside {
			do.Tell, l.told, l.toldAt = true, true, now
		}
	}
	l.held = l.held || do.Sandbox
	do.Reclaim = l.cold(svcs, m, p, false)
	return do
}

// see keeps what the services used, unless these are numbers it has already: next
// to what the machine has now, those would show that something else took the rest.
func (l *Ladder) see(now time.Time, svcs []Service, m Means, p Plan) {
	most := max(time.Minute, 3*p.Every)
	l.seen = slices.DeleteFunc(l.seen, func(s sighting) bool { return now.Sub(s.at) > most })
	if n := len(l.seen); len(svcs) == 0 || now.Sub(m.At) > most || n > 0 && !m.At.After(l.seen[n-1].at) {
		return
	}
	s := sighting{at: m.At, free: m.Free, part: m.Part, svcs: map[string]Service{}}
	for _, x := range svcs {
		s.svcs[x.ID] = x
	}
	l.seen = append(l.seen, s)
}

// paused picks who stops of those that are only paused, the longest paused first.
// They serve nobody, so all of them go before a service that runs has to sleep.
// One at a time, and once a sleep is due as many as free what that has to: a row
// of small ones would hold it up. One whose memory went to swap long ago (D467)
// frees next to none, so it goes only when the swap is what others need.
func paused(svcs []Service, v Verdict, m Means, p Plan) (ids []string) {
	least, sum := uint64(1), uint64(0)
	if v.Act {
		least = max(least, p.MinGain)
	}
	swap := !m.NoSwap && m.SwapFree < max(p.MinGain, p.Step)
	for _, s := range slices.SortedStableFunc(slices.Values(svcs), func(a, b Service) int { return a.Paused.Compare(b.Paused) }) {
		frees := s.Gain
		if swap {
			frees += s.Swap
		}
		gone := s.Swap > 0 && frees < p.Step/4 // as little as cold asks nobody for. One that has nothing anywhere is being stopped already, and worth the wait
		if s.Paused.IsZero() || sum >= least || gone {
			continue
		}
		ids, sum = append(ids, s.ID), sum+frees
	}
	return ids
}

// cold picks who gives memory back: the least important first, and the next
// class only when that one has nothing more to give. Without free swap there is
// nothing to win, since files that nobody uses count as room already. One that
// waits, or needs again what was taken, has none too many (as senpai backs off).
// Those that are paused come before all others, with all they have: nobody uses it.
func (l *Ladder) cold(svcs []Service, m Means, p Plan, harder bool) (ids []string) {
	if p.Step == 0 || m.Keep || m.SwapFree < p.Step {
		return nil
	}
	var before map[string]Service
	if len(l.seen) > 0 {
		before = l.seen[0].svcs
	}
	for _, s := range svcs {
		if !s.Paused.IsZero() && !s.Fixed && s.Gain >= p.Step/4 {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) > 0 {
		return ids
	}
	class := -1
	for _, s := range slices.SortedStableFunc(slices.Values(svcs), func(a, b Service) int { return cmp.Compare(a.Class, b.Class) }) {
		was, seen := before[s.ID]
		needs := s.Stall >= p.StallLimit || seen && s.Refaults > was.Refaults+p.Step/4
		if s.Class < 0 || s.Fixed || s.Gain < s.Keep+p.Step || class >= 0 && s.Class != class || harder && !s.Pushed || !harder && needs {
			continue
		}
		class = s.Class
		ids = append(ids, s.ID)
	}
	return ids
}

// grows is the service whose memory grows by most of what the machine loses, ""
// when it is not one alone. other: it goes to something that is not a service.
func (l *Ladder) grows() (id string, other bool) {
	if len(l.seen) < 2 {
		return "", false
	}
	a, b := l.seen[0], l.seen[len(l.seen)-1]
	was := a.free
	for i, s := range a.svcs {
		if _, runs := b.svcs[i]; !runs {
			was += s.Gain + s.Swap // it stopped, and what it freed is no sign that nothing grows
		}
	}
	lost := was - min(was, b.free)
	if lost < 16<<20 { // less is nobody's leak
		return "", false
	}
	var all, most uint64
	for i, s := range b.svcs {
		was, there := a.svcs[i]
		n := s.Gain + s.Swap - min(was.Gain+was.Swap, s.Gain+s.Swap)
		if all += n; there && n >= lost/2 && n > most && s.Paused.IsZero() { // that one takes no more
			id, most = i, n
		}
	}
	return id, id == "" && all < lost/2 && !a.part && !b.part
}

// spared says whether a service that was just woken is left alone. What it takes
// while it starts is no leak, but what it takes later is.
func (l *Ladder) spared(now time.Time, s Service, grower string, p Plan) bool {
	leaks := s.ID == grower && l.seen[0].at.Sub(s.Woke) >= p.Cooldown
	return now.Before(s.SpareUntil) && !leaks
}

// Order sorts the services that may sleep, first first.
func (l *Ladder) Order(now time.Time, svcs []Service, p Plan) []Service {
	grower, _ := l.grows()
	first := func(a, b bool) int { // the one it is true for
		switch {
		case a == b:
			return 0
		case a:
			return -1
		}
		return 1
	}
	out := slices.DeleteFunc(slices.Clone(svcs), func(s Service) bool { return s.Class < 0 })
	slices.SortStableFunc(out, func(a, b Service) int {
		return cmp.Or(
			first(!l.spared(now, a, grower, p), !l.spared(now, b, grower, p)), // not the same one again while there is another
			cmp.Compare(a.Class, b.Class),
			first(a.ID == grower, b.ID == grower), // a leak, not its quiet neighbour
			first(!a.Elsewhere, !b.Elsewhere),
			first(a.Preview, b.Preview),
			first(a.Wakes, b.Wakes), // a person has to start the others
			first(a.Quiet, b.Quiet),
			cmp.Compare(b.Gain, a.Gain),
		)
	})
	return out
}

// victim is the service whose sleep helps, nil when none does. outside: what
// takes the memory may not sleep.
func (l *Ladder) victim(now time.Time, svcs []Service, p Plan) (s *Service, outside bool) {
	order := slices.DeleteFunc(l.Order(now, svcs, p), func(s Service) bool { return s.ID == l.pick.who && !l.pick.done }) // that one is on its way
	id, other := l.grows()
	outside = other || id != "" && !slices.ContainsFunc(order, func(s Service) bool { return s.ID == id })
	if outside && now.Sub(l.pick.alone) < p.Outside {
		return nil, true // it takes all that a sleep frees. One made room for people to look, and more would only feed it
	}
	for rest := order; s == nil && len(rest) > 0; { // class by class: what little a low one holds is no reason to stop a normal one, if together they free enough
		n := slices.IndexFunc(rest, func(s Service) bool {
			return s.Class != rest[0].Class || l.spared(now, s, id, p) != l.spared(now, rest[0], id, p)
		})
		if n < 0 {
			n = len(rest)
		}
		s, rest = helps(rest[:n], p.MinGain, id), rest[n:]
	}
	if s == nil {
		s = helps(order, p.MinGain, id)
	}
	if s != nil {
		l.was, l.pick = l.pick, pick{at: now, who: s.ID, alone: l.pick.alone}
		if outside {
			l.pick.alone = now
		}
	}
	return s, outside
}

// helps is the first of these whose sleep frees enough. Many small ones help
// together, one after another, but not one that has next to nothing. A leak ends
// with the one that leaks, however small it is yet.
func helps(svcs []Service, least uint64, leak string) *Service {
	first := func(least uint64) *Service {
		if i := slices.IndexFunc(svcs, func(s Service) bool { return s.Gain >= least || s.ID == leak }); i >= 0 {
			return &svcs[i]
		}
		return nil
	}
	var all uint64
	for _, s := range svcs {
		all += s.Gain
	}
	if s := first(least); s != nil || len(svcs) == 0 || all < least {
		return s
	}
	return first(all / uint64(len(svcs)) / 2)
}
