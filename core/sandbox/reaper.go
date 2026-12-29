package sandbox

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
)

// Start settles sandboxes a restart left half-way and runs the timeout loop until Stop.
func (m *Manager) Start() {
	m.wg.Add(2)
	go m.poolLoop() // pool.go
	go func() {
		defer m.wg.Done()
		m.recover(m.ctx)
		for {
			m.reapAll(m.ctx)
			select {
			case <-m.ctx.Done():
				return
			case <-time.After(setReapEvery.Get(m.cfg, config.Instance)):
			}
		}
	}()
}

// Halt ends saves and restores in progress, so nothing that waits for one holds
// a shutdown up. Their backends finish them, and the next start settles them.
func (m *Manager) Halt() { m.stop() }

// Stop ends background work; sandboxes keep running.
func (m *Manager) Stop() {
	m.stop()
	m.wg.Wait()
}

// recover settles what a server restart interrupted: a start never finished,
// terminals that were attached. A pause or resume it cut off is the reaper's to settle.
func (m *Manager) recover(ctx context.Context) {
	recs, err := all[record](ctx, m.st, KindSandbox, nil)
	if err != nil {
		m.log.Warn("sandbox: listing sandboxes", "err", err)
		return
	}
	for _, rec := range recs {
		if rec.Clock.Attached { // its sessions ended with the server: as if the last one just left
			rec.Clock = settleAttached(rec.Clock, m.o.Now(), setHoldIdle.Get(m.cfg, rec.env().chain()))
			if err := m.save(ctx, rec); err != nil {
				m.log.Warn("sandbox: settling its terminals after a restart", "sandbox", rec.ID, "err", err)
			}
		}
		if rec.State == StateCreating {
			rec.State, rec.Message = StateFailed, "The server restarted while it was starting. Delete it and create it again."
			if err := m.save(ctx, rec); err != nil {
				m.log.Warn("sandbox: settling after a restart", "sandbox", rec.ID, "err", err)
			}
		}
	}
}

// Reap pauses or deletes sandboxes whose time ran out (base and extra at 0,
// while ticking), deletes paused ones past sandbox.paused_retention, settles
// pauses and resumes whose answer was lost, and deletes leftover checkpoints.
func (m *Manager) Reap(ctx context.Context) { m.reapAll(ctx).Wait() }

// reapAll starts a pass over every machine side by side, so one that answers
// slowly holds up nobody else's, and skips one whose last pass still runs.
func (m *Manager) reapAll(ctx context.Context) *sync.WaitGroup {
	var wg sync.WaitGroup
	recs, err := all[record](ctx, m.st, KindSandbox, nil)
	if err != nil {
		m.log.Warn("sandbox: listing sandboxes", "err", err)
		return &wg
	}
	by := map[string][]*record{}
	for _, rec := range recs {
		node := nodeOf(rec.Backend)
		by[node] = append(by[node], rec)
	}
	pass := func(what string, f func()) {
		m.mu.Lock()
		busy := m.reaping[what]
		m.reaping[what] = true
		m.mu.Unlock()
		if busy {
			return
		}
		m.wg.Add(1)
		wg.Go(func() {
			defer m.wg.Done()
			defer func() { m.mu.Lock(); delete(m.reaping, what); m.mu.Unlock() }()
			f()
		})
	}
	for node, recs := range by {
		pass(node, func() { m.reapNode(ctx, node, recs) })
	}
	pass("leftovers", func() { m.dropLeftovers(ctx) }) // no node is called that: their ids have a prefix
	return &wg
}

func (m *Manager) reapNode(ctx context.Context, node string, recs []*record) {
	if m.NodeGone(node) { // removed, and the server stopped before all of its sandboxes said so
		if err := m.LoseNode(ctx, node); err != nil {
			m.log.Warn("sandbox: marking what ran on a removed node", "node", node, "err", err)
		}
		return
	}
	now := m.o.Now()
	for _, rec := range recs {
		if ctx.Err() != nil || m.away(rec.Backend) {
			return // its node is out of reach: handled once it is back
		}
		chain := rec.env().chain()
		switch {
		case rec.State == StatePausing || rec.State == StateResuming:
			m.settle(ctx, rec.ID)
		case rec.State == StatePaused && rec.PausedAt != nil:
			if keep := setPausedRetention.Get(m.cfg, chain); keep > 0 && !rec.OnlyCopy && !rec.RunForever && now.Sub(*rec.PausedAt) > keep {
				m.reap(ctx, rec.ID, "delete", "paused longer than sandbox.paused_retention", func(r *record, now time.Time) bool {
					return r.State == StatePaused && !r.RunForever && r.PausedAt != nil && now.Sub(*r.PausedAt) > keep
				})
			}
		case rec.State != StateCreating && m.timedOut(rec, now):
			if _, known := m.capabilities(ctx, rec.Backend); !known {
				if _, err := m.comps.Container(rec.Backend); !errors.Is(err, component.ErrNotFound) {
					continue // its backend does not answer, so whether it can be saved is not known: never delete it for that
				}
			}
			action := setTimeoutAction.Get(m.cfg, chain)
			if rec.DeleteOnTimeout {
				action = "delete"
			}
			if rec.PauseOnTimeout {
				action = "pause"
			}
			if action == "pause" && (rec.State != StateRunning || !m.checkpoints(ctx, rec.Backend)) {
				action = "delete" // nothing to save, or a backend that cannot
			}
			if action == "delete" && rec.OnlyCopy && rec.State == StateRunning {
				continue // it stays up: its owner is told so when they stop it
			}
			if action == "delete" && rec.SnapshotBeforeDelete && rec.State == StateRunning && m.checkpoints(ctx, rec.Backend) {
				if _, err := m.TakeSnapshot(ctx, rec.ID, "", "timeout"); err != nil {
					// Pause instead of losing its state (sandbox.paused_retention then applies).
					m.log.Warn("sandbox: snapshot before the timeout deletes it failed; pausing it instead", "sandbox", rec.ID, "err", err)
					action = "pause"
				}
			}
			m.reap(ctx, rec.ID, action, "past its timeout", func(r *record, now time.Time) bool { return r.State == rec.State && m.timedOut(r, now) })
		}
	}
}

// reap acts on a sandbox if it is still due: the pass may have listed it minutes
// ago, while others were being saved, and someone may have used it since.
func (m *Manager) reap(ctx context.Context, id, action, why string, due func(*record, time.Time) bool) {
	unlock := m.lock(id)
	defer unlock()
	rec, err := m.load(ctx, m.st, id)
	if isGone(err) || err == nil && !due(rec, m.o.Now()) {
		return
	}
	if err == nil && action == "pause" {
		if err = m.pause(ctx, rec); Ended(err) {
			action, err = "delete", nil
		}
	}
	if err == nil && action == "delete" {
		_, err = m.drop(ctx, rec, false)
	}
	if err != nil {
		m.log.Warn("sandbox: timeout", "sandbox", id, "action", action, "why", why, "err", err)
		return
	}
	m.log.Info("sandbox: timeout", "sandbox", id, "action", action, "why", why)
}

// timedOut: rec's time ran out while ticking (not held, no session attached, not paused).
func (m *Manager) timedOut(rec *record, now time.Time) bool {
	m.show(rec, now)
	return rec.Timer.State == TimerTicking && rec.Timer.LeftMs <= 0
}
