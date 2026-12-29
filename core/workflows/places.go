package workflows

import (
	"slices"
	"sync"
)

// places are the requests that may run at once, for all projects. Who wants
// more than there are waits in the queue, and gets one when it is its turn:
// whoever has the fewest goes first, and of those the one that came first. A
// share is only for projects that have none, so that the long steps of one
// never hold up the first step of another.
type places struct {
	mu         sync.Mutex
	most, kept int // the settings, from whoever asked last
	used       int
	held       map[string]int // by project
	queue      []*unit        // each once, in the order they came
}

// take gives an environment a place, or lets it wait in the queue until it is poked.
func (s *places) take(u *unit, most, reserve int) (ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.most, s.kept = most, most*reserve/100
	if !slices.Contains(s.queue, u) {
		s.queue = append(s.queue, u)
	}
	s.turns(func(q *unit, left int) {
		if q == u {
			ok = left > 0
		}
	})
	if ok {
		s.queue = slices.DeleteFunc(s.queue, func(q *unit) bool { return q == u })
		s.used++
		s.held[u.project]++
	}
	return ok
}

// turns says for everybody in the queue how many places are left for it once
// each of those before it has one: other projects count once, its own for every
// environment. Holds mu.
func (s *places) turns(fn func(u *unit, left int)) {
	l := slices.Clone(s.queue)
	slices.SortStableFunc(l, func(a, b *unit) int { return s.held[a.project] - s.held[b.project] })
	came := map[string]int{} // project → its environments so far
	none, some := 0, 0       // projects so far that have no place, and that have one
	for _, u := range l {
		n, m, own := none, some, came[u.project]
		switch first := own == 0; {
		case s.held[u.project] > 0 && first:
			some++
		case s.held[u.project] > 0:
			m--
		case first:
			none++
		default:
			n--
		}
		if s.held[u.project] > 0 {
			n = max(n, s.kept)
		}
		fn(u, s.most-s.used-n-m-own)
		came[u.project]++
	}
}

// next wakes everybody there is a place for. All of them: who is woken may not want it any more. Holds mu.
func (s *places) next() {
	s.turns(func(u *unit, left int) {
		if left > 0 {
			u.poke()
		}
	})
}

func (s *places) give(u *unit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used--
	if s.held[u.project]--; s.held[u.project] == 0 {
		delete(s.held, u.project)
	}
	s.next()
}

// back takes a place again that was given to others for a while. Its request is over, so it need not wait for one.
func (s *places) back(u *unit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used++
	s.held[u.project]++
}

// leave: who has nothing to do any more does not hold up the others.
func (s *places) leave(u *unit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.Index(s.queue, u); i >= 0 {
		s.queue = slices.Delete(s.queue, i, i+1)
		s.next()
	}
}

// memory is what requests may use together while they are being sent.
type memory struct {
	mu          sync.Mutex
	cond        *sync.Cond
	bytes       int64
	turn, turns uint64 // whose turn it is, and how many asked
}

func newMemory() *memory {
	m := &memory{}
	m.cond = sync.NewCond(&m.mu)
	return m
}

// hold waits until there is memory for a request, and takes it: in turn, so that small ones do not pass a large one for ever.
func (m *memory) hold(n, max int64) (free func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	turn := m.turns
	for m.turns++; turn != m.turn || m.bytes > 0 && m.bytes+n > max; {
		m.cond.Wait()
	}
	m.turn++
	m.bytes += n
	m.cond.Broadcast()
	return sync.OnceFunc(func() {
		m.mu.Lock()
		m.bytes -= n
		m.mu.Unlock()
		m.cond.Broadcast()
	})
}

// hold takes memory for a request with this many bytes of results. They are there twice until it
// is sent, as they were read and as the request. Small ones have a quarter of the memory to
// themselves, so that a large one that waits holds up only other large ones.
func (e *Engine) hold(bytes int64) (free func(), small bool) {
	most := int64(SetMemory.Get(e.o.Config, instance))
	n := 2 * bytes
	if n > most/64 {
		return e.large.hold(n, most-most/4), false
	}
	return e.small.hold(n, most/4), true
}
