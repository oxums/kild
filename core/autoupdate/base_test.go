package autoupdate

import (
	"context"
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
