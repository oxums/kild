package issues

import (
	"sync"
	"time"
)

// Buckets are token buckets by key: rate a second, burst at once. They hold a bounded number of keys. When more
// come at the same time than that, the new ones share one bucket, so that an attack from many addresses takes no
// memory and does not touch those that were there before.
type Buckets struct {
	mu     sync.Mutex
	max    int
	by     map[string]*bucket
	shared bucket
	swept  time.Time
}

type bucket struct {
	left float64
	at   time.Time
}

// NewBuckets makes buckets for at most n keys.
func NewBuckets(n int) *Buckets { return &Buckets{max: n, by: map[string]*bucket{}} }

// Limit changes how many keys have a bucket of their own.
func (b *Buckets) Limit(n int) {
	b.mu.Lock()
	b.max = n
	b.mu.Unlock()
}

// Charge takes more from a key's bucket, for what a request turned out to cost. It never waits.
func (b *Buckets) Charge(key string, cost float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if x := b.by[key]; x != nil {
		x.left -= cost
	}
}

// Take takes cost from a key's bucket and returns 0, or how long to wait. Whoever has one left may take more than
// is there and waits longer next time: what something costs is often known only afterwards.
func (b *Buckets) Take(key string, rate float64, burst int, cost float64, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	x := b.by[key]
	if x == nil {
		if len(b.by) >= b.max && now.Sub(b.swept) >= time.Second {
			b.swept = now
			for k, o := range b.by {
				if o.left+now.Sub(o.at).Seconds()*rate >= float64(burst) { // as good as new
					delete(b.by, k)
				}
			}
		}
		if x = &b.shared; len(b.by) < b.max {
			x = &bucket{}
			b.by[key] = x
		}
	}
	if x.at.IsZero() {
		x.left = float64(burst)
	} else if d := now.Sub(x.at).Seconds(); d > 0 {
		x.left = min(x.left+d*rate, float64(burst))
	}
	x.at = now
	if x.left < 1 {
		return max(time.Duration((1-x.left)/rate*float64(time.Second)), time.Millisecond)
	}
	x.left -= cost
	return 0
}
