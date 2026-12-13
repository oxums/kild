package api

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
)

// Wires are derived, never drawn (D42). A wire exists between two resources
// while one references the other through its variables, or while they have
// exchanged traffic within net.wires.traffic_ttl. Traffic observations are
// added up in memory and written in one batched upsert per flush (no write per
// packet); the same tick prunes expired pairs and publishes `wires.traffic`
// (the environment's whole set of live traffic pairs) when the set changes.
//
// shortcut: the observations come from the fake backend (observeFake); P1's
// net/bridge reports real per-pair counters into the same recorder.

var (
	setTrafficTTL = config.NewDuration("net.wires.traffic_ttl", 4*time.Hour,
		config.Desc("Traffic wire lifetime", "A wire drawn because two services talked disappears after this long without traffic between them. Wires from variable references stay."),
		config.UnitOf("ms"), config.Range(60_000, float64(30*24*time.Hour/time.Millisecond)))
	setTrafficFlush = config.NewDuration("net.wires.flush_interval", 15*time.Second,
		config.Desc("Traffic flush interval", "How often observed traffic between services is written to the database and expired wires are removed."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced())
)

const (
	WireFromVars    = "vars"
	WireFromTraffic = "traffic"
)

// WireVarRef is one variable that makes a wire: From's Key references the other end.
type WireVarRef struct {
	From string `json:"from" doc:"The resource whose variable holds the reference."`
	Key  string `json:"key" doc:"The variable name, e.g. REDIS_URL."`
}

type pairKey struct{ env, a, b string }

type trafficRecorder struct {
	st store.Store

	mu      sync.Mutex
	pending map[pairKey]*domain.WireTraffic    // observed since the last flush
	live    map[string]map[[2]string]time.Time // env → pair → last seen, loaded from the store on first use
}

func newTrafficRecorder(st store.Store) *trafficRecorder {
	return &trafficRecorder{st: st, pending: map[pairKey]*domain.WireTraffic{}, live: map[string]map[[2]string]time.Time{}}
}

// observe records bytes from → to at t.
func (r *trafficRecorder) observe(envID, from, to string, bytes uint64, t time.Time) {
	if from == to || from == "" || to == "" {
		return
	}
	a, b := min(from, to), max(from, to)
	r.mu.Lock()
	defer r.mu.Unlock()
	k := pairKey{envID, a, b}
	w := r.pending[k]
	if w == nil {
		w = &domain.WireTraffic{EnvironmentID: envID, A: a, B: b}
		r.pending[k] = w
	}
	if t.After(w.LastSeen) {
		w.LastSeen = t
	}
	if from == a {
		w.BytesAToB += bytes
	} else {
		w.BytesBToA += bytes
	}
	// Known pairs stay fresh for views; a new pair joins the live set at the flush, which announces it.
	if m := r.live[envID]; m != nil {
		if old, ok := m[[2]string{a, b}]; ok && t.After(old) {
			m[[2]string{a, b}] = t
		}
	}
}

// pairs returns an environment's live traffic pairs (last seen at or after since), loading them once.
func (r *trafficRecorder) pairs(ctx context.Context, envID string, since time.Time) (map[[2]string]time.Time, error) {
	r.mu.Lock()
	m := r.live[envID]
	r.mu.Unlock()
	if m == nil {
		rows, err := r.st.WireTraffic(ctx, envID, since)
		if err != nil {
			return nil, err
		}
		m = make(map[[2]string]time.Time, len(rows))
		for _, w := range rows {
			m[[2]string{w.A, w.B}] = w.LastSeen
		}
		r.mu.Lock()
		if cur := r.live[envID]; cur != nil {
			m = cur // loaded concurrently
		} else {
			r.live[envID] = m // unflushed new pairs join at the flush, which announces them
		}
		r.mu.Unlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[[2]string]time.Time, len(m))
	for k, t := range m {
		if !t.Before(since) {
			out[k] = t
		}
	}
	return out, nil
}

// merge adds the unflushed observations to rows read from the store (newest last-seen wins).
func (r *trafficRecorder) merge(envID string, rows []domain.WireTraffic) []domain.WireTraffic {
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := make(map[[2]string]int, len(rows))
	for i, w := range rows {
		idx[[2]string{w.A, w.B}] = i
	}
	for k, w := range r.pending {
		if k.env != envID {
			continue
		}
		if i, ok := idx[[2]string{k.a, k.b}]; ok {
			if w.LastSeen.After(rows[i].LastSeen) {
				rows[i].LastSeen = w.LastSeen
			}
			continue
		}
		rows = append(rows, *w)
	}
	return rows
}

// flush writes the pending observations in one transaction, prunes pairs older
// than now-ttl and returns the environments whose set of live pairs changed.
func (r *trafficRecorder) flush(ctx context.Context, now time.Time, ttl time.Duration, emit func(tx store.Tx, envIDs []string) error) error {
	cutoff := now.Add(-ttl)
	// Load the live set of environments seen for the first time, before this batch is written.
	r.mu.Lock()
	var unloaded []string
	for k := range r.pending {
		if r.live[k.env] == nil && !slices.Contains(unloaded, k.env) {
			unloaded = append(unloaded, k.env)
		}
	}
	r.mu.Unlock()
	for _, env := range unloaded {
		if _, err := r.pairs(ctx, env, cutoff); err != nil {
			return err
		}
	}
	r.mu.Lock()
	batch := make([]domain.WireTraffic, 0, len(r.pending))
	for _, w := range r.pending {
		batch = append(batch, *w)
	}
	r.pending = map[pairKey]*domain.WireTraffic{}
	changed := map[string]bool{}
	for _, w := range batch {
		m := r.live[w.EnvironmentID]
		if m == nil {
			m = map[[2]string]time.Time{}
			r.live[w.EnvironmentID] = m
		}
		k := [2]string{w.A, w.B}
		if _, ok := m[k]; !ok {
			changed[w.EnvironmentID] = true
		}
		if w.LastSeen.After(m[k]) {
			m[k] = w.LastSeen
		}
	}
	for env, m := range r.live {
		for k, t := range m {
			if t.Before(cutoff) {
				delete(m, k)
				changed[env] = true
			}
		}
	}
	r.mu.Unlock()

	envs := make([]string, 0, len(changed))
	for env := range changed {
		envs = append(envs, env)
	}
	sort.Strings(envs)
	return r.st.Tx(ctx, func(tx store.Tx) error {
		if err := tx.RecordWireTraffic(ctx, batch); err != nil {
			return err
		}
		if _, err := tx.PruneWireTraffic(ctx, cutoff); err != nil {
			return err
		}
		if len(envs) == 0 || emit == nil {
			return nil
		}
		return emit(tx, envs)
	})
}

// ---- wire views ----

// TrafficPair is one live traffic pair, as sent in `wires.traffic` events.
type TrafficPair struct {
	A        string    `json:"a"`
	B        string    `json:"b"`
	LastSeen time.Time `json:"lastSeen"`
}

// wireViews joins the document's variable references with live traffic pairs:
// each wire once (a < b) with why it exists. Traffic to resources that are
// gone is dropped.
func wireViews(doc *domain.Document, traffic []domain.WireTraffic) []WireRef {
	byPair := map[[2]string]*WireRef{}
	get := func(a, b string) *WireRef {
		k := [2]string{min(a, b), max(a, b)}
		w := byPair[k]
		if w == nil {
			w = &WireRef{A: k[0], B: k[1], Sources: []string{}}
			byPair[k] = w
		}
		return w
	}
	vres := vars.NewResolver(doc)
	for _, id := range sortedKeys(doc.Resources) {
		vres.Edges(id, func(from, to string) {
			rid, _, _ := strings.Cut(to, "/")
			if rid == id || rid == "shared" || doc.Resources[rid] == nil {
				return
			}
			w := get(id, rid)
			_, key, _ := strings.Cut(from, "/")
			ref := WireVarRef{From: id, Key: key}
			for _, x := range w.Refs {
				if x == ref {
					return
				}
			}
			w.Refs = append(w.Refs, ref)
		})
	}
	for _, w := range byPair {
		w.Sources = append(w.Sources, WireFromVars)
	}
	for _, t := range traffic {
		if t.A == t.B || doc.Resources[t.A] == nil || doc.Resources[t.B] == nil {
			continue
		}
		w := get(t.A, t.B)
		seen := t.LastSeen.UTC()
		if w.LastSeen == nil || seen.After(*w.LastSeen) {
			w.LastSeen = &seen
		}
		if len(w.Sources) == 0 || w.Sources[len(w.Sources)-1] != WireFromTraffic {
			w.Sources = append(w.Sources, WireFromTraffic)
		}
	}
	out := make([]WireRef, 0, len(byPair))
	for _, w := range byPair {
		out = append(out, *w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].A+out[i].B < out[j].A+out[j].B })
	return out
}

// varWires is the wires from variable references alone (live samples, revision diffs).
func varWires(doc *domain.Document) []WireRef { return wireViews(doc, nil) }

// trafficRows is an environment's live traffic pairs: the store's rows merged with unflushed observations.
func (s *Server) trafficRows(ctx context.Context, ops store.Ops, envID string, now time.Time) ([]domain.WireTraffic, error) {
	rows, err := ops.WireTraffic(ctx, envID, now.Add(-setTrafficTTL.Get(s.cfg, config.Instance)))
	if err != nil {
		return nil, err
	}
	return s.traffic.merge(envID, rows), nil
}

// trafficLoop observes (fake) traffic and flushes it every net.wires.flush_interval until ctx ends.
func (s *Server) trafficLoop(ctx context.Context) {
	last := time.Now()
	for {
		every := setTrafficFlush.Get(s.cfg, config.Instance)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		now := time.Now()
		s.observeFake(ctx, last, now)
		last = now
		if err := s.flushTraffic(ctx, now); err != nil && ctx.Err() == nil {
			s.log.Warn("wire traffic flush", "err", err)
		}
	}
}

func (s *Server) flushTraffic(ctx context.Context, now time.Time) error {
	ttl := setTrafficTTL.Get(s.cfg, config.Instance)
	return s.traffic.flush(ctx, now, ttl, func(tx store.Tx, envIDs []string) error {
		evs := make([]domain.Event, 0, len(envIDs))
		for _, envID := range envIDs {
			pairs, err := s.traffic.pairs(ctx, envID, now.Add(-ttl))
			if err != nil {
				return err
			}
			list := make([]TrafficPair, 0, len(pairs))
			for k, t := range pairs {
				list = append(list, TrafficPair{A: k[0], B: k[1], LastSeen: t.UTC()})
			}
			sort.Slice(list, func(i, j int) bool { return list[i].A+list[i].B < list[j].A+list[j].B })
			evs = append(evs, store.NewEvent(ctx, domain.TopicEnv(envID), "wires.traffic", envID, list))
		}
		return tx.Emit(evs...)
	})
}

// observeFake is the fake backend's telemetry: between two running resources,
// one contacts the other when it references it through a variable, or when a
// plain variable value names the other's internal host (`redis.internal`).
// Bytes follow the same simulated rates as the wire bubble.
func (s *Server) observeFake(ctx context.Context, from, to time.Time) {
	secs := to.Sub(from).Seconds()
	for _, envID := range s.index.envIDs(ctx) {
		doc, latest, err := s.envState(ctx, envID)
		if err != nil {
			continue
		}
		for _, p := range contactPairs(doc) {
			if !running(latest[p[0]]) || !running(latest[p[1]]) || s.realLogs(p[0]) || s.realLogs(p[1]) {
				continue // real workloads: net/* reports their traffic (collectedTraffic)
			}
			out, back := wireAt(p[0], p[1], to)
			s.traffic.observe(envID, p[0], p[1], uint64(float64(out)*secs), to)
			s.traffic.observe(envID, p[1], p[0], uint64(float64(back)*secs), to)
		}
	}
}

// contactPairs is who talks to whom in the fake backend: (client, server) pairs.
func contactPairs(doc *domain.Document) [][2]string {
	seen := map[[2]string]bool{}
	var out [][2]string
	add := func(a, b string) {
		if a != b && !seen[[2]string{a, b}] {
			seen[[2]string{a, b}] = true
			out = append(out, [2]string{a, b})
		}
	}
	vres := vars.NewResolver(doc)
	hosts := domain.EffectiveHostnames(doc)
	for _, id := range sortedKeys(doc.Resources) {
		r := doc.Resources[id]
		if r == nil || !deployable(r.Kind) {
			continue
		}
		for _, ref := range vres.References(id) {
			if rr := doc.Resources[ref]; rr != nil && deployable(rr.Kind) {
				add(id, ref)
			}
		}
		for _, k := range sortedKeys(r.Variables) {
			v := r.Variables[k]
			if vars.IsSealed(v) {
				continue
			}
			for _, other := range sortedKeys(hosts) {
				if or := doc.Resources[other]; other != id && or != nil && deployable(or.Kind) && strings.Contains(strings.ToLower(v.Value), hosts[other]+".internal") {
					add(id, other)
				}
			}
		}
	}
	return out
}
