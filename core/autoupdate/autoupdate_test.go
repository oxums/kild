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
	tags      []string
	gate      error
	runs      map[string]error // image: what it lacks
	running   string           // what Runs was told that runs now
	saves     int
	backup    string
	staged    []string
	applied   []string
	restores  int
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
	f.deps["rb"] = &domain.Deployment{ID: "rb", State: domain.DeployDeploying, CreatedAt: time.Now()}
	return "rb", nil
}
func (f *fakeHost) Notify(_ context.Context, _ Service, kind, _ string) {
	f.notes = append(f.notes, kind)
}
func (f *fakeHost) Tags(context.Context, string, int) ([]string, error) { return f.tags, nil }
func (f *fakeHost) Labels(context.Context, string) (map[string]string, error) {
	return map[string]string{"org.opencontainers.image.source": "https://github.com/acme/app"}, nil
}
func (f *fakeHost) Runs(_ context.Context, _ Service, image, running string) error {
	f.running = running
	return f.runs[image]
}
func (f *fakeHost) Gate(context.Context, Service) error { return f.gate }
func (f *fakeHost) Save(_ context.Context, _ Service, before string) ([]Saved, error) {
	f.saves++
	out := []Saved{{Kind: "snapshot", ID: "snap1", ResourceID: "vol", State: "done"}}
	if before == BeforeBoth || before == BeforeBackup {
		out = append(out, Saved{Kind: "backup", ID: "bkp1", ResourceID: "r", State: "pending"})
	}
	return out, nil
}
func (f *fakeHost) BackupState(context.Context, string) (string, string, error) {
	return f.backup, "", nil
}
func (f *fakeHost) Stage(_ context.Context, s Service, image, _ string) (string, error) {
	f.staged = append(f.staged, image)
	return "cs" + image, nil
}
func (f *fakeHost) ApplyStaged(_ context.Context, _ Service, id string) error {
	f.applied = append(f.applied, id)
	f.svcs[0].Image = strings.TrimPrefix(id, "cs") // the document now runs it
	return nil
}
func (f *fakeHost) Discard(context.Context, Service, string) error { return nil }
func (f *fakeHost) Restore(context.Context, Service, []Saved) (string, error) {
	f.restores++
	return "restored", nil
}
func (f *fakeHost) Audit(context.Context, Service, string, map[string]string) {}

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

// TestNoBuildForThisCPU: a new version without a build for the service's
// architecture is not announced, staged or deployed, and is once it has one.
func TestNoBuildForThisCPU(t *testing.T) {
	e, f := setup(t, ModeAuto)
	ctx, now := context.Background(), time.Now()
	e.Tick(ctx, now)
	lacks := errors.New("nginx:latest has no riscv64 build")
	f.digest, f.runs = d2, map[string]error{"nginx:latest@" + d2: lacks}
	now = now.Add(7 * time.Hour)
	e.Tick(ctx, now)
	if st := e.Status("e", "r"); st.Status != StatusError || st.Latest != d1 || !strings.Contains(st.Error, "riscv64") || len(f.deploys) != 0 {
		t.Fatalf("%+v, deploys %v", st, f.deploys)
	}
	if f.running != "nginx:latest@"+d1 {
		t.Errorf("the host was told that %s runs", f.running)
	}
	f.runs = nil
	e.Tick(ctx, now.Add(7*time.Hour))
	if len(f.deploys) != 1 {
		t.Fatalf("the build arrived, deploys %v", f.deploys)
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
