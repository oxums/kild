package sandbox_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/sandbox"
)

// TestTimer: a sandbox's base and extra time through add, keep_alive, a
// terminal, a command, a hold and a server restart, on a fake clock (D151).
func TestTimer(t *testing.T) {
	w := newWorld(t)
	ctx := w.ctx
	left := func(id string) (*sandbox.Timer, time.Duration) {
		t.Helper()
		sb, err := w.m.Get(ctx, id)
		must(t, err)
		return sb.Timer, sb.TimeoutAt.Sub(w.now)
	}

	sb, err := w.m.Create(ctx, w.env, "usr_test", sandbox.SandboxCreate{}, true)
	must(t, err)
	if tm, d := left(sb.ID); d != 20*time.Minute || tm.State != sandbox.TimerTicking {
		t.Fatalf("new: %s %+v", d, tm)
	}

	// The owner's example: base 20, add 10, 2 minutes pass, keep alive: 28 left.
	add, err := w.m.AddTime(ctx, sb.ID, 600)
	must(t, err)
	if add.Clipped || add.LeftMs != (30*time.Minute).Milliseconds() {
		t.Fatalf("add: %+v", add)
	}
	w.now = w.now.Add(2 * time.Minute)
	if tm, _ := left(sb.ID); tm.ExtraLeftMs != (8*time.Minute).Milliseconds() || tm.BaseLeftMs != (20*time.Minute).Milliseconds() {
		t.Fatalf("extra runs down first: %+v", tm)
	}
	_, err = w.m.KeepAlive(ctx, sb.ID)
	must(t, err)
	if _, d := left(sb.ID); d != 28*time.Minute {
		t.Fatalf("after keep_alive: %s, want 28m", d)
	}

	// Extra time stops at sandbox.extra_max, and the answer says so.
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sandbox.extra_max", 30*60_000, ""))
	add, err = w.m.AddTime(ctx, sb.ID, 3600)
	must(t, err)
	if !add.Clipped || add.AddedMs != (22*time.Minute).Milliseconds() || add.LeftMs != (50*time.Minute).Milliseconds() {
		t.Fatalf("capped add: %+v", add)
	}

	// A terminal stops the clock; when it leaves, the base refills.
	w.now = w.now.Add(5 * time.Minute) // extra 30 → 25
	release := w.m.Attach(sb.ID)
	w.now = w.now.Add(3 * time.Hour)
	if tm, d := left(sb.ID); tm.State != sandbox.TimerTerminal || d != 45*time.Minute {
		t.Fatalf("attached: %s %+v", d, tm)
	}
	w.m.Reap(ctx)
	if got, _ := w.m.Get(ctx, sb.ID); got.State != sandbox.StateRunning {
		t.Fatalf("reaped while attached: %s", got.State)
	}
	release()
	release() // once only
	if tm, d := left(sb.ID); tm.State != sandbox.TimerTicking || d != 45*time.Minute {
		t.Fatalf("detached: %s %+v", d, tm)
	}

	// A command refills the base.
	w.now = w.now.Add(30 * time.Minute) // extra 25 → 0, base 20 → 15
	if tm, _ := left(sb.ID); tm.ExtraLeftMs != 0 || tm.BaseLeftMs != (15*time.Minute).Milliseconds() {
		t.Fatalf("before the command: %+v", tm)
	}
	_, err = w.m.Run(ctx, sb.ID, sandbox.SandboxExec{Command: "true"})
	must(t, err)
	if _, d := left(sb.ID); d != 20*time.Minute {
		t.Fatalf("after a command: %s", d)
	}

	// A hold stops it; a request keeps the hold; sandbox.hold_idle without one ends it.
	held, err := w.m.Hold(ctx, sb.ID)
	must(t, err)
	if held.Timer.State != sandbox.TimerHeld || held.Timer.HoldEndsAt == nil || !held.Timer.HoldEndsAt.Equal(w.now.Add(time.Hour).UTC()) {
		t.Fatalf("held: %+v", held.Timer)
	}
	w.now = w.now.Add(50 * time.Minute)
	w.m.Touch(ctx, held)
	w.now = w.now.Add(55 * time.Minute)
	if tm, d := left(sb.ID); tm.State != sandbox.TimerHeld || d != 20*time.Minute {
		t.Fatalf("held after a request: %s %+v", d, tm)
	}
	w.now = w.now.Add(10 * time.Minute) // the hold ended 5 minutes ago
	if tm, d := left(sb.ID); tm.State != sandbox.TimerTicking || d != 15*time.Minute {
		t.Fatalf("after hold_idle: %s %+v", d, tm)
	}

	// A restart keeps the buckets and ends attached sessions with a refill.
	_, err = w.m.AddTime(ctx, sb.ID, 60)
	must(t, err)
	w.m.Attach(sb.ID) // never released: the server stops
	w.now = w.now.Add(10 * time.Minute)
	m2 := sandbox.New(sandbox.Options{Store: w.st, Config: w.cfg, Components: w.c, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return w.now }})
	m2.Start()
	defer m2.Stop()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		got, err := m2.Get(ctx, sb.ID)
		must(t, err)
		if got.Timer.ExtraLeftMs == 60_000 && got.Timer.BaseLeftMs == (20*time.Minute).Milliseconds() && got.Timer.State == sandbox.TimerTicking {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after a restart: %+v", got.Timer)
		}
	}
}
