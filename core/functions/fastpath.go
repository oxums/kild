package functions

// Off the request path (D168): two things every HTTP invocation used to do
// inline. The serving deployment was read from the database twice per
// gateway request (the host check, then Invoke), each read decoding every
// serving snapshot of the environment; and the invocation record was written
// before the answer went out, on SQLite's single writer.

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

var (
	SetServingCacheTTL = config.NewDuration("functions.gateway.serving_cache_ttl", time.Second, config.UnitOf("ms"), config.Range(0, 60_000),
		config.GroupOf("Functions"), config.IsAdvanced(), config.ZeroMeans("Off"),
		config.Desc("Serving deployment cache", "How long a function's serving deployment is reused between requests before it is read again. "+
			"A deploy on this server clears it at once; this bounds how long a deploy made through another server takes to be seen. 0: read it on every request."))
	SetWriteQueue = config.NewInt("functions.invocations.write_queue", 1024, config.Range(1, 1_000_000), config.GroupOf("Functions"), config.IsAdvanced(),
		config.Desc("Invocation write queue", "Invocation records waiting to be stored after their answer went out. When it is full (the database is slower than the calls), "+
			"records are stored before the answer again, which slows calls but loses none. Read when the server starts."))
)

// servingCache keeps Serving's answers per function. Entries are shared and
// read-only. A deployment event committed here clears it; gen makes a read
// that raced that clear (it began before the commit) skip storing what it read.
type servingCache struct {
	mu    sync.Mutex
	gen   uint64
	m     map[string]servingEntry
	swept time.Time
}

type servingEntry struct {
	d    *domain.Deployment
	snap *deploy.Snapshot
	at   time.Time
}

// get is the entry for key when younger than ttl, and the generation a read
// that misses must pass to put.
func (c *servingCache) get(key string, ttl time.Duration) (servingEntry, uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	return e, c.gen, ok && time.Since(e.at) < ttl
}

// put stores e unless the cache was cleared since gen was read; entries past
// ttl go at most once per ttl, so functions no longer called don't pile up.
func (c *servingCache) put(key string, gen uint64, e servingEntry, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen != c.gen {
		return
	}
	if c.m == nil {
		c.m = map[string]servingEntry{}
	}
	if time.Since(c.swept) > ttl {
		c.swept = time.Now()
		for k, old := range c.m {
			if time.Since(old.at) >= ttl {
				delete(c.m, k)
			}
		}
	}
	c.m[key] = e
}

func (c *servingCache) clear() {
	c.mu.Lock()
	c.gen++
	clear(c.m)
	c.mu.Unlock()
}

// deploymentChanged reports whether a commit touched deployments, which may
// change what serves.
func deploymentChanged(cm store.Commit) bool {
	for _, ev := range cm.Events {
		if strings.HasPrefix(ev.Kind, "deployment.") {
			return true
		}
	}
	return false
}

// recordWriter stores invocation records in order, one at a time, after
// their answers went out.
type recordWriter struct {
	once sync.Once
	ch   chan recordJob
	full atomic.Bool // the queue overflowed and has not drained since; logged once per episode
}

// recordJob is a record to store, or (rec nil) a flush marker to close.
type recordJob struct {
	ctx  context.Context
	rec  *store.Record
	done chan struct{}
}

func (s *Service) recordQueue() chan recordJob {
	w := &s.recw
	w.once.Do(func() {
		w.ch = make(chan recordJob, max(1, SetWriteQueue.Get(s.Config, config.Instance)))
		go s.drain(w.ch)
	})
	return w.ch
}

// drain is the writer: it stores ch's records one at a time, for good.
func (s *Service) drain(ch chan recordJob) {
	for j := range ch {
		if j.rec != nil {
			s.putRecord(j.ctx, j.rec)
		}
		if len(ch) == 0 && s.recw.full.Swap(false) {
			s.Log.Info("invocation write queue drained: records are stored after the answer again")
		}
		if j.done != nil {
			close(j.done)
		}
	}
}

// keep stores rec after the answer, or before it when now is set or the
// queue is full: a record is never dropped.
func (s *Service) keep(ctx context.Context, rec *store.Record, now bool) {
	ctx = context.WithoutCancel(ctx) // the caller's request ends before the write
	if now {
		s.putRecord(ctx, rec)
		return
	}
	select {
	case s.recordQueue() <- recordJob{ctx: ctx, rec: rec}:
	default:
		if !s.recw.full.Swap(true) {
			s.Log.Warn("invocation write queue is full: the database is slower than the calls, so records are stored before each answer until it drains, which slows calls. "+
				"Raise it (kild config set functions.invocations.write_queue 4096, then restart), or lower functions.invocations.max_per_second", "size", cap(s.recw.ch))
		}
		s.putRecord(ctx, rec)
	}
}

func (s *Service) putRecord(ctx context.Context, rec *store.Record) {
	if err := s.Store.PutRecord(ctx, rec); err != nil {
		s.Log.Warn("record invocation: it is missing from the function's Invocations tab (its log line and live event went out)", "function", rec.ScopeID, "err", err)
	}
}

// FlushRecords waits until every record queued so far is stored, or ctx ends.
func (s *Service) FlushRecords(ctx context.Context) {
	done := make(chan struct{})
	select {
	case s.recordQueue() <- recordJob{done: done}:
	case <-ctx.Done():
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}
