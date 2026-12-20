package queues

import (
	"context"
	"sort"
	"time"

	"connectrpc.com/connect"

	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
)

// Sample is a queue's state at one moment, for its card sparkline and the
// Metrics tab. Rates are per second over the interval before it.
type Sample struct {
	At          time.Time `json:"at"`
	Ready       uint64    `json:"ready"`
	Inflight    uint64    `json:"inflight"`
	Dead        uint64    `json:"dead"`
	Delayed     uint64    `json:"delayed"`
	OldestAgeMs int64     `json:"oldestAgeMs" doc:"Age of the oldest ready message; 0 when none waits."`
	Published   float64   `json:"published" doc:"Messages published a second."`
	Acked       float64   `json:"acked" doc:"Messages acknowledged a second."`
	Failed      float64   `json:"failed" doc:"Failed deliveries (nacks) a second."`
	SizeBytes   uint64    `json:"sizeBytes"`

	totals [4]uint64 // published, acked, nacked, dead_lettered: for the next rate
}

type ring struct {
	buf  []Sample
	next int
	full bool
}

func (r *ring) add(s Sample, size int) {
	if len(r.buf) != size {
		old := r.list()
		r.buf, r.next, r.full = make([]Sample, size), 0, false
		for _, x := range old[max(0, len(old)-size):] {
			r.add(x, size)
		}
	}
	r.buf[r.next] = s
	r.next = (r.next + 1) % size
	if r.next == 0 {
		r.full = true
	}
}

func (r *ring) list() []Sample {
	if r == nil || len(r.buf) == 0 {
		return nil
	}
	if !r.full {
		return append([]Sample(nil), r.buf[:r.next]...)
	}
	return append(append([]Sample(nil), r.buf[r.next:]...), r.buf[:r.next]...)
}

func (r *ring) last() (Sample, bool) {
	l := r.list()
	if len(l) == 0 {
		return Sample{}, false
	}
	return l[len(l)-1], true
}

// SampleOf turns store stats into a sample, with rates against prev.
func SampleOf(now time.Time, st *queuev1.StatsResponse, prev *Sample) Sample {
	out := Sample{At: now, Ready: st.Ready, Inflight: st.Inflight, Dead: st.Dead, Delayed: st.Delayed, SizeBytes: st.SizeBytes,
		totals: [4]uint64{st.Published, st.Acked, st.Nacked, st.DeadLettered}}
	if st.OldestReadyMs > 0 {
		out.OldestAgeMs = max(now.UnixMilli()-st.OldestReadyMs, 0)
	}
	if prev != nil && !prev.At.IsZero() {
		if secs := now.Sub(prev.At).Seconds(); secs > 0 {
			rate := func(i int) float64 {
				if out.totals[i] < prev.totals[i] { // the store was reset (purge on q/redis, a restore)
					return 0
				}
				return float64(out.totals[i]-prev.totals[i]) / secs
			}
			out.Published, out.Acked, out.Failed = rate(0), rate(1), rate(2)
		}
	}
	return out
}

// sample records every live queue's stats and tells watching dashboards.
func (s *Service) sample(ctx context.Context) {
	s.mu.Lock()
	recs := make([]Record, 0, len(s.recs))
	for _, r := range s.recs {
		if r.DeletedAt == nil {
			recs = append(recs, *r)
		}
	}
	s.mu.Unlock()
	size := SetMetricsPoints.Get(s.cfg, nil)
	for _, r := range recs {
		if ctx.Err() != nil {
			return
		}
		b, err := s.Backend(r.Instance)
		if err != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, SetOpTimeout.Get(s.cfg, nil))
		st, err := b.Stats(cctx, connect.NewRequest(&queuev1.StatsRequest{Queue: Name(r.ProjectID, r.ResourceID)}))
		cancel()
		if err != nil {
			continue
		}
		s.mu.Lock()
		rg := s.samples[r.ResourceID]
		if rg == nil {
			rg = &ring{}
			s.samples[r.ResourceID] = rg
		}
		var prev *Sample
		if p, ok := rg.last(); ok {
			prev = &p
		}
		smp := SampleOf(s.now(), st.Msg, prev)
		rg.add(smp, size)
		s.mu.Unlock()
		if s.o.Live != nil {
			s.o.Live(ctx, r.EnvironmentID, "queue.stats", r.ResourceID, map[string]any{"queue": r.ResourceID, "sample": smp, "consumers": len(s.Consumers(r.ResourceID))})
		}
	}
}

// Samples are a queue's recent samples, oldest first.
func (s *Service) Samples(queueID string) []Sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.samples[queueID].list()
}

// Consumer is a client that pulled from a queue recently.
type Consumer struct {
	Client   string    `json:"client" doc:"The client's address and user agent."`
	LastPull time.Time `json:"lastPull"`
	Pulls    uint64    `json:"pulls"`
	Waiting  bool      `json:"waiting" doc:"A long poll of it is waiting now."`
}

type consumerSeen struct {
	at      time.Time
	pulls   uint64
	waiting int
}

// Seen records a pull by client; done ends a waiting one.
func (s *Service) Seen(queueID, client string, waiting bool) (done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.seen[queueID]
	if m == nil {
		m = map[string]consumerSeen{}
		s.seen[queueID] = m
	}
	if len(m) > 10_000 { // a flood of distinct clients: forget the idle ones
		win := SetConsumerWindow.Get(s.cfg, nil)
		for k, c := range m {
			if c.waiting == 0 && s.now().Sub(c.at) > win {
				delete(m, k)
			}
		}
	}
	c := m[client]
	c.at, c.pulls = s.now(), c.pulls+1
	if waiting {
		c.waiting++
	}
	m[client] = c
	return func() {
		if !waiting {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if c, ok := s.seen[queueID][client]; ok {
			c.waiting--
			c.at = s.now()
			s.seen[queueID][client] = c
		}
	}
}

// Consumers are the clients that pulled within queue.consumers.window.
func (s *Service) Consumers(queueID string) []Consumer {
	s.mu.Lock()
	defer s.mu.Unlock()
	win := SetConsumerWindow.Get(s.cfg, nil)
	out := []Consumer{}
	for k, c := range s.seen[queueID] {
		if c.waiting > 0 || s.now().Sub(c.at) <= win {
			out = append(out, Consumer{Client: k, LastPull: c.at, Pulls: c.pulls, Waiting: c.waiting > 0})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastPull.After(out[j].LastPull) })
	return out
}
