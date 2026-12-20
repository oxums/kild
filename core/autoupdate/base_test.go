package autoupdate

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

// baseSetup follows one base image, golang:1.26, built at d1.
func baseSetup(t *testing.T, mode string, pinned bool) (*Engine, *fakeHost) {
	e, f := setup(t, mode)
	f.svcs[0].Image = "golang:1.26"
	f.svcs[0].Policy.Source = SourceBase
	f.svcs[0].Bases = []BaseImage{{Ref: "golang:1.26", Digest: d1, Pinned: pinned}}
	return e, f
}

func TestBaseWatchDedupe(t *testing.T) {
	e, f := baseSetup(t, ModeNotify, false)
	ctx, now := context.Background(), time.Now()
	step := func(dg string) {
		f.digest = dg
		now = now.Add(7 * time.Hour)
		e.Tick(ctx, now)
	}
	e.Tick(ctx, now)
	if st := e.Status("e", "r"); st.Current != d1 || st.Status != StatusUpToDate {
		t.Fatalf("baseline %+v", st)
	}
	step(d2) // moved: one notice
	step(d1) // moved back: nothing to say
	step(d2) // moved again to a digest already announced
	step(d2) // the registry repeats itself
	if len(f.notes) != 1 {
		t.Fatalf("one notice per reference and digest, got %v", f.notes)
	}
	step(d3)
	if len(f.notes) != 2 {
		t.Fatalf("a new digest is announced, got %v", f.notes)
	}
	if st := e.Status("e", "r"); st.Status != StatusAvailable || st.Latest != d3 {
		t.Fatalf("state %+v", st)
	}
}

func TestBaseWatchBackoff(t *testing.T) {
	e, f := baseSetup(t, ModeNotify, false)
	ctx, now := context.Background(), time.Now()
	e.Tick(ctx, now)
	f.digestErr = errors.New("429 Too Many Requests")
	now = now.Add(7 * time.Hour)
	e.Tick(ctx, now)
	st := e.Status("e", "r")
	if st.Status != StatusError || !st.NextCheck.After(now) || len(f.notes) != 0 {
		t.Fatalf("a registry error backs off without a notice: %+v notes %v", st, f.notes)
	}
	if st.Current != d1 {
		t.Fatalf("the error must not change what runs: %+v", st)
	}
	f.digestErr, f.digest = nil, d2
	e.Tick(ctx, st.NextCheck)
	if len(f.notes) != 1 {
		t.Fatalf("after the backoff the move is announced once, got %v", f.notes)
	}
}

func TestBasePinned(t *testing.T) {
	e, f := baseSetup(t, ModeAuto, true)
	ctx, now := context.Background(), time.Now()
	e.Tick(ctx, now)
	f.digest = d2
	e.Tick(ctx, now.Add(7*time.Hour))
	if st := e.Status("e", "r"); st.Status != StatusUpToDate || len(f.notes) != 0 || len(f.deploys) != 0 {
		t.Fatalf("a pinned base never moves: %+v notes %v deploys %v", st, f.notes, f.deploys)
	}
}

func TestBaseRebuildNoLoop(t *testing.T) {
	t.Run("failed rebuild", func(t *testing.T) {
		e, f := baseSetup(t, ModeAuto, false)
		ctx, now := context.Background(), time.Now()
		e.Tick(ctx, now)
		f.digest = d2
		now = now.Add(7 * time.Hour)
		e.Tick(ctx, now)
		if len(f.deploys) != 1 || f.deploys[0] != "" {
			t.Fatalf("a moved base rebuilds (no image given): %q", f.deploys)
		}
		f.deps["dep1"].State = domain.DeployFailed
		e.Tick(ctx, now.Add(time.Second))
		for i := 1; i <= 3; i++ {
			e.Tick(ctx, now.Add(time.Duration(i)*7*time.Hour))
		}
		if len(f.deploys) != 1 {
			t.Fatalf("a failed rebuild is not retried: %d deploys", len(f.deploys))
		}
		if st := e.Status("e", "r"); st.Status != StatusSkipped && st.Status != StatusFailed {
			t.Fatalf("state %+v", st)
		}
	})
	t.Run("rebuild kept the old base", func(t *testing.T) {
		e, f := baseSetup(t, ModeAuto, false)
		ctx, now := context.Background(), time.Now()
		e.Tick(ctx, now)
		f.digest = d2
		now = now.Add(7 * time.Hour)
		e.Tick(ctx, now)
		f.deps["dep1"].State = domain.DeployActive
		e.Tick(ctx, now.Add(time.Second))
		e.Tick(ctx, now.Add(2*time.Minute)) // soak passes; the build still says d1
		for i := 1; i <= 3; i++ {
			e.Tick(ctx, now.Add(time.Duration(i)*7*time.Hour))
		}
		if len(f.deploys) != 1 {
			t.Fatalf("a rebuild that kept the old base is not repeated: %d deploys", len(f.deploys))
		}
		st := e.Status("e", "r")
		if st.Status != StatusSkipped || st.Current != d1 {
			t.Fatalf("want skipped with d1 running, got %+v", st)
		}
	})
}
