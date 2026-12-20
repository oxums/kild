package gate

import (
	"crypto/sha256"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// Rate limiting is GCRA, the generic cell rate algorithm (Brandur Leach,
// "Rate Limiting, Cells, and GCRA", https://brandur.org/rate-limiting; the
// algorithm as in https://en.wikipedia.org/wiki/Generic_cell_rate_algorithm,
// and as the Go library throttled implements it). Each key stores one time,
// the theoretical arrival time (TAT) of its next request; a request is
// allowed when max(TAT, now) + T - now <= burst*T, where T is the emission
// interval (period / rate), and then TAT becomes max(TAT, now) + T. No
// background refill, exact burst handling, eight bytes of state per key.
//
// Times are durations since the limiter started, read through the monotonic
// clock and never allowed to go back, so a wall-clock change neither refills
// nor locks out a bucket.

const shards = 64

// BucketKey identifies one bucket. Keys are hashed, so memory per key is
// fixed and header values are never kept.
type BucketKey [16]byte

// KeyOf hashes the parts of a bucket's identity.
func KeyOf(parts ...string) BucketKey {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	var k BucketKey
	copy(k[:], h.Sum(nil))
	return k
}

type shard struct {
	mu        sync.Mutex
	tat       map[BucketKey]int64
	lastSweep int64
}

// Limiter is a capped, sharded map of GCRA buckets.
type Limiter struct {
	start    time.Time
	last     atomic.Int64 // the latest elapsed time seen: the clock never goes back
	maxKeys  atomic.Int64
	keys     atomic.Int64
	overflow atomic.Uint64 // new keys let through because the map was full
	swept    atomic.Int64  // when the whole map was last swept
	sweepNs  int64
	sh       [shards]shard
}

// NewLimiter makes a limiter holding at most maxKeys buckets.
func NewLimiter(maxKeys int) *Limiter {
	l := &Limiter{start: time.Now(), sweepNs: int64(time.Second)}
	l.last.Store(math.MinInt64) // a time read just before start counts as negative, not as start
	l.maxKeys.Store(int64(maxKeys))
	for i := range l.sh {
		l.sh[i].tat = map[BucketKey]int64{}
	}
	return l
}

// SetMaxKeys changes the cap (gate.rate.max_keys); buckets over it expire.
func (l *Limiter) SetMaxKeys(n int) { l.maxKeys.Store(int64(n)) }

// Keys is how many buckets are held.
func (l *Limiter) Keys() int { return int(l.keys.Load()) }

// Overflow counts new keys let through because the map was full.
func (l *Limiter) Overflow() uint64 { return l.overflow.Load() }

// elapsed is now as nanoseconds since the start, never less than before.
func (l *Limiter) elapsed(now time.Time) int64 {
	e := int64(now.Sub(l.start))
	for {
		last := l.last.Load()
		if e <= last {
			return last
		}
		if l.last.CompareAndSwap(last, e) {
			return e
		}
	}
}

// Verdict is one decision of the limiter.
type Verdict struct {
	Allowed    bool
	Wait       time.Duration // until the request would be allowed (0 when allowed now)
	Remaining  int           // requests left at once after this one
	Reset      time.Duration // until the bucket is full again
	Overflowed bool          // let through because the map was full
}

// Take counts one request against key, with emission interval t and burst
// b. A request over the limit is still taken (its slot reserved) when it
// would be allowed within maxWait, for "slow down"; Wait then says how long
// to hold it. maxWait 0: over the limit is never taken.
func (l *Limiter) Take(key BucketKey, t time.Duration, b int, now time.Time, maxWait time.Duration) Verdict {
	e := l.elapsed(now)
	if l.keys.Load() >= l.maxKeys.Load() {
		l.sweepAll(e)
	}
	return l.take(key, int64(t), int64(b), e, int64(maxWait), true)
}

// Peek is Take without counting: what the next request would get.
func (l *Limiter) Peek(key BucketKey, t time.Duration, b int, now time.Time) Verdict {
	return l.take(key, int64(t), int64(b), l.elapsed(now), 0, false)
}

func (l *Limiter) take(key BucketKey, t, b, now, maxWait int64, commit bool) Verdict {
	if t <= 0 {
		t = 1
	}
	if b < 1 {
		b = 1
	}
	s := &l.sh[key[0]%shards]
	s.mu.Lock()
	defer s.mu.Unlock()
	tat, ok := s.tat[key]
	if !ok {
		if commit && l.keys.Load() >= l.maxKeys.Load() {
			// Fail open: an attack with many keys must not grow memory,
			// and a legitimate new client is not refused for it.
			l.overflow.Add(1)
			return Verdict{Allowed: true, Remaining: int(b - 1), Overflowed: true}
		}
		tat = now
	}
	base := max(tat, now)
	newTAT := base + t
	limit := b * t
	wait := newTAT - now - limit // > 0: over the limit by this much
	v := Verdict{Allowed: wait <= 0}
	switch {
	case v.Allowed:
	case commit && maxWait > 0 && wait <= maxWait:
		v.Wait = time.Duration(wait)
	default:
		v.Wait = time.Duration(wait)
		v.Reset = time.Duration(tat - now)
		v.Remaining = 0
		return v
	}
	if commit {
		if !ok {
			l.keys.Add(1)
		}
		s.tat[key] = newTAT
		if now-s.lastSweep > l.sweepNs {
			l.sweep(s, now)
		}
	}
	v.Reset = time.Duration(newTAT - now)
	if rem := (limit - (newTAT - now)) / t; rem > 0 {
		v.Remaining = int(rem)
	}
	return v
}

// sweepAll sweeps every shard, at most once per sweep interval: the map is
// full, so expired buckets elsewhere must make room before new keys fail open.
func (l *Limiter) sweepAll(now int64) {
	last := l.swept.Load()
	if now-last <= l.sweepNs && last != 0 || !l.swept.CompareAndSwap(last, now) {
		return
	}
	for i := range l.sh {
		s := &l.sh[i]
		s.mu.Lock()
		l.sweep(s, now)
		s.mu.Unlock()
	}
}

// sweep drops the shard's buckets that are full again (TAT in the past):
// such a bucket behaves exactly like a missing one.
func (l *Limiter) sweep(s *shard, now int64) {
	s.lastSweep = now
	for k, tat := range s.tat {
		if tat <= now {
			delete(s.tat, k)
			l.keys.Add(-1)
		}
	}
}
