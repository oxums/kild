package sandbox

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// A sandbox's timeout (D151) is two buckets: base, refilled to the sandbox's
// base length by activity (keep_alive, a command, the last terminal leaving),
// and extra, added by timeout/add and never refilled. While it ticks, extra
// runs down first, then base; at both 0 sandbox.timeout_action happens.
// Nothing ticks while a terminal or SSH session is attached (in memory), while
// it is held (until sandbox.hold_idle passes with no request touching it),
// while it runs forever (until someone switches that off), or while it is paused. The clock is stored with the record as of At, so it
// survives a restart, and every change that starts or stops the ticking runs
// it forward to now first.

// Timer states.
const (
	TimerTicking  = "ticking"
	TimerTerminal = "terminal"
	TimerHeld     = "held"
	TimerForever  = "forever"
	TimerOff      = "off"
)

// clock is a sandbox's stored timeout.
type clock struct {
	BaseMs      int64     `json:"baseMs"`
	BaseLeftMs  int64     `json:"baseLeftMs"`
	ExtraLeftMs int64     `json:"extraLeftMs"`
	At          time.Time `json:"at"` // when the lefts were true
	Held        bool      `json:"held,omitempty"`
	ActiveAt    time.Time `json:"activeAt,omitzero"`  // the last request while held
	Attached    bool      `json:"attached,omitempty"` // a session was attached (a restart ends it: recover)
}

// advance runs c forward to now. frozen: nothing ticked since At (a session
// attached, or not running). A hold freezes it until ActiveAt+holdIdle, when it
// ends by itself and ticking resumes from there.
func (c clock) advance(now time.Time, frozen bool, holdIdle time.Duration) clock {
	from := c.At
	if c.Held {
		end := c.ActiveAt.Add(holdIdle)
		if now.Before(end) {
			frozen = true
		} else {
			c.Held = false
			if end.After(from) {
				from = end
			}
		}
	}
	if !frozen && now.After(from) {
		d := now.Sub(from).Milliseconds()
		x := min(d, c.ExtraLeftMs)
		c.ExtraLeftMs -= x
		c.BaseLeftMs = max(c.BaseLeftMs-(d-x), 0)
	}
	if now.After(c.At) {
		c.At = now
	}
	return c
}

func (c clock) leftMs() int64 { return c.BaseLeftMs + c.ExtraLeftMs }

// Timer is a sandbox's timeout as the API shows it.
type Timer struct {
	State       string     `json:"state" enum:"ticking,terminal,held,forever,off" doc:"ticking: its time runs down, extra first, then base. terminal: a terminal or SSH session is attached and nothing runs down; when the last one leaves the base refills. held: POST /v1/sandboxes/{id}/hold stopped it (see holdEndsAt). forever: Run forever is on, and nothing runs down. off: it is paused, pausing, resuming or lost."`
	BaseMs      int64      `json:"baseMs" doc:"Its base length (sandbox.timeout, or what setTimeout or resume asked for): what activity refills baseLeftMs to."`
	BaseLeftMs  int64      `json:"baseLeftMs" doc:"Base time left. Refilled by POST keep_alive, every command, and the last terminal leaving."`
	ExtraLeftMs int64      `json:"extraLeftMs" doc:"Time added with POST timeout/add, used up before the base and never refilled; at most sandbox.extra_max."`
	LeftMs      int64      `json:"leftMs" doc:"baseLeftMs + extraLeftMs: what is left as of at."`
	At          time.Time  `json:"at" doc:"When these were measured. While ticking, subtract the time since."`
	HoldEndsAt  *time.Time `json:"holdEndsAt,omitempty" doc:"While held: when the hold ends by itself unless a request touches the sandbox first (its last request + sandbox.hold_idle)."`
	HoldIdleMs  int64      `json:"holdIdleMs" doc:"sandbox.hold_idle here: how long a hold lasts without requests."`
}

// frozen: whether nothing ticks for rec now, holds aside.
func (m *Manager) frozen(rec *record) bool {
	switch rec.State {
	case StatePaused, StatePausing, StateResuming, StateLost:
		return true
	}
	if rec.RunForever {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attached[rec.ID] > 0
}

// clockAt is rec's clock run forward to now. A record from before D151 has
// none: its old deadline becomes the base left.
func (m *Manager) clockAt(rec *record, now time.Time) clock {
	c := rec.Clock
	if c.At.IsZero() {
		base := setTimeout.Get(m.cfg, rec.env().chain()).Milliseconds()
		c = clock{BaseMs: base, BaseLeftMs: min(max(rec.TimeoutAt.Sub(now).Milliseconds(), 0), base), At: now}
	}
	return c.advance(now, m.frozen(rec), setHoldIdle.Get(m.cfg, rec.env().chain()))
}

// show fills in rec's timer and deadline for the API.
func (m *Manager) show(rec *record, now time.Time) {
	c := m.clockAt(rec, now)
	idle := setHoldIdle.Get(m.cfg, rec.env().chain())
	t := &Timer{State: TimerTicking, BaseMs: c.BaseMs, BaseLeftMs: c.BaseLeftMs, ExtraLeftMs: c.ExtraLeftMs, LeftMs: c.leftMs(), At: c.At.UTC(), HoldIdleMs: idle.Milliseconds()}
	if c.Held {
		end := c.ActiveAt.Add(idle).UTC()
		t.HoldEndsAt, t.State = &end, TimerHeld
	}
	switch {
	case rec.State == StatePaused || rec.State == StatePausing || rec.State == StateResuming || rec.State == StateLost:
		t.State = TimerOff
	case rec.RunForever:
		t.State = TimerForever
	case m.frozen(rec):
		t.State = TimerTerminal
	}
	rec.Timer = t
	if rec.Node = nodeOf(rec.Backend); rec.Node != "" && m.o.Nodes != nil && (rec.NodeName == "" || m.o.Nodes.Has(rec.Node)) { // a removed node keeps the name it was saved with
		rec.NodeName = m.o.Nodes.Name(rec.Node)
	}
	rec.TimeoutAt = c.At.Add(time.Duration(c.leftMs()) * time.Millisecond).UTC()
}

// retime changes a sandbox's clock under its lock: f gets it run forward to now.
func (m *Manager) retime(ctx context.Context, id string, f func(rec *record, now time.Time) error) (*record, error) {
	unlock := m.lock(id)
	defer unlock()
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return nil, err
	}
	now := m.o.Now()
	rec.Clock = m.clockAt(rec, now)
	if err := f(rec, now); err != nil {
		return nil, err
	}
	return rec, m.save(ctx, rec)
}

// KeepAlive refills a sandbox's base time; its extra time stays.
func (m *Manager) KeepAlive(ctx context.Context, id string) (*Sandbox, error) {
	rec, err := m.retime(ctx, id, func(rec *record, _ time.Time) error {
		rec.Clock.BaseLeftMs = rec.Clock.BaseMs
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &rec.Sandbox, nil
}

// TimeAdded answers POST /v1/sandboxes/{id}/timeout/add.
type TimeAdded struct {
	Sandbox *Sandbox `json:"sandbox"`
	LeftMs  int64    `json:"leftMs" doc:"Time left now (base + extra)."`
	AddedMs int64    `json:"addedMs" doc:"What was added: less than asked when clipped."`
	Clipped bool     `json:"clipped" doc:"sandbox.extra_max cut it short: its extra time is at the most allowed."`
	MaxMs   int64    `json:"maxMs" doc:"sandbox.extra_max here."`
}

// AddTime adds seconds to a sandbox's extra time, up to sandbox.extra_max.
func (m *Manager) AddTime(ctx context.Context, id string, seconds int) (*TimeAdded, error) {
	if seconds <= 0 {
		return nil, problem(422, "invalid", "Nothing to add", "Send seconds above 0, e.g. {\"seconds\": 600} for 10 minutes.")
	}
	out := &TimeAdded{}
	rec, err := m.retime(ctx, id, func(rec *record, _ time.Time) error {
		out.MaxMs = setExtraMax.Get(m.cfg, rec.env().chain()).Milliseconds()
		want := int64(seconds) * 1000
		out.AddedMs = max(min(want, out.MaxMs-rec.Clock.ExtraLeftMs), 0)
		out.Clipped = out.AddedMs < want
		rec.Clock.ExtraLeftMs += out.AddedMs
		return nil
	})
	if err != nil {
		return nil, err
	}
	out.Sandbox, out.LeftMs = &rec.Sandbox, rec.Clock.leftMs()
	return out, nil
}

// Hold stops a sandbox's time running down until Release, or until
// sandbox.hold_idle passes with no request touching it.
func (m *Manager) Hold(ctx context.Context, id string) (*Sandbox, error) {
	rec, err := m.retime(ctx, id, func(rec *record, now time.Time) error {
		rec.Clock.Held, rec.Clock.ActiveAt = true, now
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &rec.Sandbox, nil
}

// Release ends a hold: its time runs down again from where it was.
func (m *Manager) Release(ctx context.Context, id string) (*Sandbox, error) {
	rec, err := m.retime(ctx, id, func(rec *record, _ time.Time) error {
		rec.Clock.Held = false
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &rec.Sandbox, nil
}

// RunForever switches a sandbox's timeout off until someone switches it on
// again; then its base time is full, so that it does not end at once.
func (m *Manager) RunForever(ctx context.Context, id string, on bool) (*Sandbox, error) {
	rec, err := m.retime(ctx, id, func(rec *record, _ time.Time) error {
		if rec.RunForever == on {
			return nil
		}
		if on {
			for k := range rec.Metadata {
				if strings.HasPrefix(k, "kild.") {
					return problem(409, "conflict", "This sandbox belongs to a dev box or a coding task", "Kild starts and ends it with its owner. To keep a dev box up for longer, raise devbox.idle_timeout.")
				}
			}
			if err := m.mayRunForever(rec.env().chain()); err != nil {
				return err
			}
		}
		rec.RunForever, rec.Clock.Held, rec.Clock.BaseLeftMs = on, false, rec.Clock.BaseMs
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &rec.Sandbox, nil
}

func (m *Manager) mayRunForever(chain config.Chain) error {
	if setForever.Get(m.cfg, chain) {
		return nil
	}
	return problem(403, "run_forever_disabled", "Run forever is off here", "sandbox.run_forever is off for this environment, so every sandbox has a timeout. An admin can turn it on in Settings → Config.")
}

// Touch counts a request on a held sandbox as activity (its hold idles from now).
// Callers pass the view they already loaded, so a sandbox not held costs nothing.
func (m *Manager) Touch(ctx context.Context, sb *Sandbox) {
	if sb.Timer == nil || sb.Timer.HoldEndsAt == nil {
		return
	}
	_, err := m.retime(ctx, sb.ID, func(rec *record, now time.Time) error {
		if rec.Clock.Held {
			rec.Clock.ActiveAt = now
		}
		return nil
	})
	if err != nil {
		m.log.Warn("sandbox: keeping its hold", "sandbox", sb.ID, "err", err)
	}
}

// reset refills the base after activity (a command).
func (m *Manager) reset(ctx context.Context, id string) error {
	_, err := m.KeepAlive(ctx, id)
	return err
}

// Attach marks an interactive session (a terminal, SSH) on a sandbox: nothing
// runs down while one is. release ends it (once); the last one refills the base.
func (m *Manager) Attach(id string) (release func()) {
	m.attachDelta(id, 1)
	var once sync.Once
	return func() { once.Do(func() { m.attachDelta(id, -1) }) }
}

func (m *Manager) attachDelta(id string, d int) {
	ran := false
	_, err := m.retime(m.ctx, id, func(rec *record, _ time.Time) error {
		ran = true
		n := m.count(id, d)
		rec.Clock.Attached = n > 0
		if n == 0 {
			rec.Clock.BaseLeftMs = rec.Clock.BaseMs
		}
		return nil
	})
	if !ran { // gone or unreadable: the count still moves, so an ended session is not left counted
		m.count(id, d)
	}
	if err != nil {
		m.log.Warn("sandbox: a session attached or left", "sandbox", id, "delta", d, "err", err)
	}
}

// count moves the number of sessions attached to id and returns it.
func (m *Manager) count(id string, d int) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.attached[id] + d
	if n <= 0 {
		delete(m.attached, id)
		return 0
	}
	m.attached[id] = n
	return n
}

// settleAttached ends, after a restart, the sessions that were attached (they
// ended with the server): nothing ticked, and the base refills.
func settleAttached(c clock, now time.Time, holdIdle time.Duration) clock {
	c = c.advance(now, true, holdIdle)
	c.Attached, c.BaseLeftMs = false, c.BaseMs
	return c
}
