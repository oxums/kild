package autoupdate

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

type fakeHost struct {
	svcs      []Service
	digest    string
	digestErr error
	deploys   []string
	deps      map[string]*domain.Deployment
	rollbacks int
	prefetch  []string
	notes     []string
}

func (f *fakeHost) Services(context.Context) ([]Service, error) { return f.svcs, nil }
func (f *fakeHost) Digest(_ context.Context, ref string) (string, error) {
	if strings.Contains(ref, "@") {
		return "", errors.New("digest in followed ref")
	}
	return f.digest, f.digestErr
}
func (f *fakeHost) Prefetch(_ context.Context, ref string) error {
	f.prefetch = append(f.prefetch, ref)
	return nil
}
func (f *fakeHost) Deploy(_ context.Context, _ Service, image, _ string) (string, error) {
	f.deploys = append(f.deploys, image)
	id := "dep" + string(rune('0'+len(f.deploys)))
	f.deps[id] = &domain.Deployment{ID: id, State: domain.DeployDeploying, CreatedAt: time.Now()}
	return id, nil
}
func (f *fakeHost) Deployment(_ context.Context, id string) (*domain.Deployment, error) {
	return f.deps[id], nil
}
func (f *fakeHost) Rollback(context.Context, Service, string) (string, error) {
	f.rollbacks++
	return "rb", nil
}
func (f *fakeHost) Notify(_ context.Context, _ Service, kind, _ string) {
	f.notes = append(f.notes, kind)
}

const (
	d1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	d2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	d3 = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

func setup(t *testing.T, mode string) (*Engine, *fakeHost) {
	f := &fakeHost{digest: d1, deps: map[string]*domain.Deployment{},
		svcs: []Service{{ProjectID: "p", EnvironmentID: "e", ResourceID: "r", Name: "web", Image: "nginx:latest",
			Policy: Policy{Mode: mode, Soak: time.Minute, Rollback: true}}}}
	cfg := config.NewResolver(nil, nil)
	return New(f, cfg, filepath.Join(t.TempDir(), "state.json"), nil), f
}

func TestAutoDeploySoakAndRollback(t *testing.T) {
	e, f := setup(t, ModeAuto)
	ctx, now := context.Background(), time.Now()
	e.Tick(ctx, now)
	if st := e.Status("e", "r"); st.Current != d1 || st.Status != StatusUpToDate {
		t.Fatalf("baseline %+v", st)
	}
	// Not due yet: no check even though the tag moved.
	f.digest = d2
	e.Tick(ctx, now.Add(time.Minute))
	if len(f.deploys) != 0 {
		t.Fatal("checked before the interval")
	}
	now = now.Add(7 * time.Hour)
	e.Tick(ctx, now)
	if len(f.deploys) != 1 || f.deploys[0] != "nginx:latest@"+d2 {
		t.Fatalf("deploys %v", f.deploys)
	}
	f.deps["dep1"].State = domain.DeployActive
	e.Tick(ctx, now.Add(10*time.Second))
	if st := e.Status("e", "r"); st.Status != StatusSoaking {
		t.Fatalf("want soaking, got %+v", st)
	}
	e.Tick(ctx, now.Add(2*time.Minute))
	if st := e.Status("e", "r"); st.Status != StatusUpToDate || st.Current != d2 {
		t.Fatalf("after soak %+v", st)
	}
	// Next version crashes during soak: rolled back and skipped, never retried.
	f.digest = d3
	now = now.Add(7 * time.Hour)
	e.Tick(ctx, now)
	f.deps["dep2"].State = domain.DeployActive
	e.Tick(ctx, now.Add(time.Second))
	f.deps["dep2"].State = domain.DeployCrashed
	e.Tick(ctx, now.Add(2*time.Second))
	st := e.Status("e", "r")
	if f.rollbacks != 1 || st.Status != StatusRolledBack || st.Current != d2 || len(st.Skipped) != 1 {
		t.Fatalf("rollback %d %+v", f.rollbacks, st)
	}
	e.Tick(ctx, now.Add(8*time.Hour))
	if len(f.deploys) != 2 {
		t.Fatalf("a skipped digest was deployed again: %v", f.deploys)
	}
	// State survives a restart.
	e2 := New(f, e.cfg, e.path, nil)
	if st := e2.Status("e", "r"); st == nil || st.Current != d2 || len(st.History) < 4 {
		t.Fatalf("reloaded %+v", st)
	}
}

func TestNotifyStageApplySkip(t *testing.T) {
	e, f := setup(t, ModeNotify)
	ctx := context.Background()
	e.Tick(ctx, time.Now())
	f.digest = d2
	st, err := e.Check(ctx, "e", "r")
	if err != nil || st.Status != StatusAvailable || len(f.deploys) != 0 || len(f.notes) != 1 {
		t.Fatalf("notify %+v %v %v", st, err, f.notes)
	}
	st, err = e.Skip(ctx, "e", "r", "")
	if err != nil || st.Status != StatusSkipped {
		t.Fatalf("skip %+v %v", st, err)
	}
	st, err = e.Apply(ctx, "e", "r") // a person may still apply a skipped version
	if err != nil || st.Status != StatusDeploying || len(f.deploys) != 1 {
		t.Fatalf("apply %+v %v", st, err)
	}
	if _, err := e.Apply(ctx, "e", "r"); err == nil {
		t.Fatal("a second apply during a deployment was accepted")
	}
	f.deps["dep1"].State = domain.DeployFailed
	e.Tick(ctx, time.Now())
	if st := e.Status("e", "r"); st.Status != StatusFailed || st.Current != d1 {
		t.Fatalf("failed deploy %+v", st)
	}

	e, f = setup(t, ModeStage)
	e.Tick(ctx, time.Now())
	f.digest = d2
	if st, _ := e.Check(ctx, "e", "r"); st.Status != StatusStaged || len(f.prefetch) != 1 || f.prefetch[0] != "nginx:latest@"+d2 {
		t.Fatalf("stage %+v %v", st, f.prefetch)
	}
	if _, err := e.Check(ctx, "e", "nope"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("unknown service: %v", err)
	}
}

func TestCheckErrorBacksOff(t *testing.T) {
	e, f := setup(t, ModeNotify)
	f.digestErr = errors.New("registry down")
	now := time.Now()
	e.Tick(ctx(), now)
	st := e.Status("e", "r")
	if st.Status != StatusError || st.Error == "" || !st.NextCheck.After(now.Add(10*time.Minute)) {
		t.Fatalf("error state %+v", st)
	}
	e.svcsSchedule(f, "0 3 * * *")
	f.digestErr = nil
	e.Tick(ctx(), now.Add(time.Hour))
	if st := e.Status("e", "r"); st.NextCheck.UTC().Hour() != 3 {
		t.Fatalf("schedule ignored: next %v", st.NextCheck)
	}
}

func ctx() context.Context { return context.Background() }

func (e *Engine) svcsSchedule(f *fakeHost, s string) { f.svcs[0].Policy.Schedule = s }
