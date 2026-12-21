package sandbox

import (
	"context"
	"errors"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Start settles sandboxes a restart left half-way and runs the timeout loop until Stop.
func (m *Manager) Start() {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.recover(m.ctx)
		for {
			m.Reap(m.ctx)
			select {
			case <-m.ctx.Done():
				return
			case <-time.After(setReapEvery.Get(m.cfg, config.Instance)):
			}
		}
	}()
}

// Stop ends background work; sandboxes keep running.
func (m *Manager) Stop() {
	m.stop()
	m.wg.Wait()
}

// recover settles what a server restart interrupted: a start never finished,
// a pause or resume whose answer was lost, terminals that were attached.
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
		switch rec.State {
		case StateCreating:
			rec.State, rec.Message = StateFailed, "The server restarted while it was starting. Delete it and create it again."
		case StatePausing: // the checkpoint may or may not have finished: running again is what the backend can tell
			rec.State, rec.Message = StateRunning, "The server restarted while it was pausing; it was left running. Pause it again."
			m.live(ctx, rec.Backend, []*record{rec})
		case StateResuming:
			rec.State, rec.Message = StatePaused, "The server restarted while it was resuming. Resume it again."
		default:
			continue
		}
		if err := m.save(ctx, rec); err != nil {
			m.log.Warn("sandbox: settling after a restart", "sandbox", rec.ID, "err", err)
		}
	}
}

// Reap pauses or deletes sandboxes whose time ran out (base and extra at 0,
// while ticking), and deletes paused ones past sandbox.paused_retention.
func (m *Manager) Reap(ctx context.Context) {
	recs, err := all[record](ctx, m.st, KindSandbox, nil)
	if err != nil {
		m.log.Warn("sandbox: listing sandboxes", "err", err)
		return
	}
	now := m.o.Now()
	for _, rec := range recs {
		if ctx.Err() != nil {
			return
		}
		chain := rec.env().chain()
		switch {
		case rec.State == StatePaused && rec.PausedAt != nil:
			if keep := setPausedRetention.Get(m.cfg, chain); keep > 0 && now.Sub(*rec.PausedAt) > keep {
				m.reap(ctx, rec.ID, "delete", "paused longer than sandbox.paused_retention")
			}
		case rec.State != StateCreating && m.timedOut(rec, now):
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
			if action == "delete" && rec.SnapshotBeforeDelete && rec.State == StateRunning && m.checkpoints(ctx, rec.Backend) {
				if _, err := m.TakeSnapshot(ctx, rec.ID, "", "timeout"); err != nil {
					// Pause instead of losing its state (sandbox.paused_retention then applies).
					m.log.Warn("sandbox: snapshot before the timeout deletes it failed; pausing it instead", "sandbox", rec.ID, "err", err)
					action = "pause"
				}
			}
			m.reap(ctx, rec.ID, action, "past its timeout")
		}
	}
}

func (m *Manager) reap(ctx context.Context, id, action, why string) {
	var err error
	if action == "pause" {
		var p *Problem
		if _, err = m.Pause(ctx, id); errors.As(err, &p) && p.Status == 409 { // its process already ended: nothing to save
			action, err = "delete", m.Delete(ctx, id)
		}
	} else {
		err = m.Delete(ctx, id)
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
