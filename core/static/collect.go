package static

// The core's side of request counts (D307): it reads kild static-serve's
// counters at most once per maxAge, however many environments are watched,
// and keeps, per site, the requests per second over the last read and running
// totals that only grow while the core runs (a restart of kild static-serve
// starts its counters again: the core adds what came after, never less).

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// SiteRate is a site's requests as the core last read them.
type SiteRate struct {
	PerSec float64 // every live request (previews left out), per second over the last read's window
	Totals Counts  // since the core started, by class (ClassAll…; previews at Preview+ClassAll…)
}

// Collector turns successive Stats into rates and running totals.
type Collector struct {
	mu     sync.Mutex
	boot   string
	at     time.Time // the last read
	last   map[string]Counts
	totals map[string]Counts
	rates  map[string]float64
}

// Update folds a read made at now in. A changed boot means the counters
// started again: what they show now all came after the restart. A count
// lower than the last one (it cannot be, within one boot) counts as a restart
// of that site's counter. Rates are never negative; the first read has none.
func (c *Collector) Update(st Stats, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.totals == nil {
		c.totals = map[string]Counts{}
	}
	from := c.at
	restarted := st.Boot != c.boot
	if restarted {
		c.last = nil
		if !from.IsZero() && st.Started.After(from) {
			from = st.Started // the window starts when the new process did
		}
		for k := range c.totals {
			if _, ok := st.Sites[k]; !ok {
				delete(c.totals, k) // a site gone (deleted) or quiet since the restart: its stored counter restarts, which readers treat as a reset
			}
		}
	}
	dt := now.Sub(from).Seconds()
	rates := make(map[string]float64, len(st.Sites))
	for k, cur := range st.Sites {
		prev := c.last[k]
		var d Counts
		for i := range cur {
			if cur[i] >= prev[i] {
				d[i] = cur[i] - prev[i]
			} else {
				d[i] = cur[i]
			}
		}
		t := c.totals[k]
		for i := range t {
			t[i] += d[i]
		}
		c.totals[k] = t
		if !c.at.IsZero() && dt > 0 && d[ClassAll] > 0 {
			rates[k] = float64(d[ClassAll]) / dt
		}
	}
	c.boot, c.at, c.last, c.rates = st.Boot, now, st.Sites, rates
}

// Fail records a read that failed: no rates until the next good one (the
// totals stay, so stored counters do not drop).
func (c *Collector) Fail() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rates = nil
}

// At is the last read's time.
func (c *Collector) At() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

// Sites is a copy of every site's rate and totals.
func (c *Collector) Sites() map[string]SiteRate {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]SiteRate, len(c.totals))
	for k, t := range c.totals {
		out[k] = SiteRate{PerSec: c.rates[k], Totals: t}
	}
	return out
}

// ReadStats asks kild static-serve at addr for its counts.
func ReadStats(ctx context.Context, addr, token string, timeout time.Duration) (Stats, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+StatsPath, nil)
	if err != nil {
		return Stats{}, err
	}
	req.Header.Set(TokenHdr, token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return Stats{}, err
	}
	defer func() { _ = res.Body.Close() }() // read below
	if res.StatusCode != http.StatusOK {
		return Stats{}, fmt.Errorf("kild static-serve answered %s (an older version without counts, or another data directory's process)", res.Status)
	}
	return ParseStats(res.Body)
}

// Rates reads kild static-serve's counts when the last read is older than
// maxAge (one reader at a time; the others wait and share its answer) and
// returns every site's rate and totals, keyed "<env>/<res>".
func (s *Service) Rates(ctx context.Context, maxAge time.Duration) map[string]SiteRate {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	now := s.Now()
	if at := s.Counts.At(); at.IsZero() || now.Sub(at) >= maxAge {
		st, err := s.readStats(ctx)
		if err != nil {
			s.Counts.Fail()
			s.Log.Debug("static sites: read request counts", "err", err)
		} else {
			s.Counts.Update(st, now)
		}
	}
	return s.Counts.Sites()
}

func (s *Service) readStats(ctx context.Context) (Stats, error) {
	if !s.Sup.Status().Running {
		return Stats{}, fmt.Errorf("kild static-serve is not running")
	}
	tok, err := s.Blobs.ReadToken()
	if err != nil {
		return Stats{}, err
	}
	return ReadStats(ctx, s.Sup.Addr(), tok, SetStatsTimeout.Get(s.Config, config.Instance))
}
