package api

import (
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/functions"
)

// fnRates turns functions' running counts (functions.Count) into per-second
// rates for the live metrics samples: the change since the function's previous
// sample. No reads beyond the in-memory counts.
type fnRates struct {
	mu   sync.Mutex
	prev map[string]fnMark
}

type fnMark struct {
	t           time.Time
	total, http uint64
}

// at is a function's invocations and HTTP requests per second since its last
// sample. The first sample, one after a gap longer than maxGap (nobody
// watched), and one after a server restart reset the counts answer 0.
func (r *fnRates) at(id string, c functions.Count, now time.Time, maxGap time.Duration) (inv, req float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prev == nil {
		r.prev = map[string]fnMark{}
	}
	p, ok := r.prev[id]
	r.prev[id] = fnMark{now, c.Total, c.HTTP}
	dt := now.Sub(p.t)
	if !ok || dt <= 0 || dt > maxGap || c.Total < p.total || c.HTTP < p.http {
		return 0, 0
	}
	return float64(c.Total-p.total) / dt.Seconds(), float64(c.HTTP-p.http) / dt.Seconds()
}
