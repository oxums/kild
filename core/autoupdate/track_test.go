package autoupdate

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

func TestPickTag(t *testing.T) {
	tags := []string{"1.2.3", "1.2.9", "1.3.0", "2.0.0", "1.2.10-alpine", "1.2.4-alpine", "1.4", "latest", "1.2.11-rc1", "v1.2.12"}
	for _, c := range []struct{ track, cur, want string }{
		{TrackPatch, "1.2.3", "v1.2.12"},
		{TrackMinor, "1.2.3", "1.3.0"},
		{TrackMajor, "1.2.3", "2.0.0"},
		{TrackPatch, "1.2.3-alpine", "1.2.10-alpine"}, // the suffix is a variant: kept
		{TrackMinor, "1.3", "1.4"},                    // precision kept: 1.3 never moves to 1.3.0
		{TrackPatch, "1.4", ""},                       // two parts: patch has nothing to move
		{TrackMajor, "2.0.0", ""},
	} {
		got, err := PickTag(c.track, "", c.cur, tags, nil)
		if err != nil || got != c.want {
			t.Errorf("%s from %s: %q %v, want %q", c.track, c.cur, got, err, c.want)
		}
	}
	if got, _ := PickTag(TrackMajor, "", "1.2.3", tags, []string{"2.*"}); got != "1.3.0" {
		t.Errorf("skip glob: %q", got)
	}
	if _, err := PickTag(TrackMinor, "", "latest", tags, nil); err == nil {
		t.Error("a non-version tag was accepted on a semver track")
	}
	got, err := PickTag(TrackPattern, `^main-(?P<version>\d+)$`, "main-9", []string{"main-9", "main-10", "main-2", "dev-99"}, nil)
	if err != nil || got != "main-10" {
		t.Errorf("pattern: %q %v (numerical order wanted)", got, err)
	}
	if _, err := PickTag(TrackPattern, `(`, "x", nil, nil); err == nil {
		t.Error("a broken pattern was accepted")
	}
	if !MajorChange("17", "18") || MajorChange("17.1", "17.2") || !Newer("17", "18") || Newer("17-alpine", "18") {
		t.Error("Newer / MajorChange")
	}
}

func tagSetup(t *testing.T, p Policy) (*Engine, *fakeHost) {
	e, f := setup(t, p.Mode)
	f.svcs[0].Image, f.svcs[0].Policy = "app:1.2.3", p
	f.tags = []string{"1.2.3"}
	return e, f
}

// A minor-track update in auto mode: saved first (snapshot, then a backup job),
// applied as a changeset, deployed, and on a crash rolled back with the
// document reverted and, once the rollback runs, what was saved restored.
func TestTagUpdateSaveRollbackRestore(t *testing.T) {
	e, f := tagSetup(t, Policy{Mode: ModeAuto, Track: TrackMinor, Before: BeforeBoth, Soak: time.Minute, Rollback: true, Restore: true})
	now := time.Now()
	e.Tick(ctx(), now)
	if st := e.Status("e", "r"); st.Status != StatusUpToDate || st.Current != "1.2.3" {
		t.Fatalf("baseline %+v", st)
	}
	f.tags = append(f.tags, "1.3.0", "2.0.0")
	f.backup = "pending"
	st, _ := e.Check(ctx(), "e", "r")
	if st.Status != StatusPreparing || st.Latest != "1.3.0" || len(st.Saved) != 2 || len(f.deploys) != 0 || st.Changelog == "" {
		t.Fatalf("preparing %+v", st)
	}
	f.backup = "done"
	e.Tick(ctx(), now.Add(time.Minute))
	st = e.Status("e", "r")
	if st.Status != StatusDeploying || len(f.applied) != 1 || f.deploys[0] != "app:1.3.0" || f.svcs[0].Image != "app:1.3.0" {
		t.Fatalf("deploying %+v applied %v deploys %v", st, f.applied, f.deploys)
	}
	f.deps["dep1"].State = domain.DeployActive
	e.Tick(ctx(), now.Add(2*time.Minute))
	f.deps["dep1"].State = domain.DeployCrashed
	e.Tick(ctx(), now.Add(3*time.Minute))
	st = e.Status("e", "r")
	if st.Status != StatusRolledBack || f.rollbacks != 1 || f.svcs[0].Image != "app:1.2.3" || st.Skipped[0] != "1.3.0" || !strings.HasSuffix(st.Error, willRestore) {
		t.Fatalf("rolled back %+v image %s", st, f.svcs[0].Image)
	}

	// Kild starts again meanwhile. Nothing else happens to the service until the rollback runs.
	e = New(f, e.cfg, e.path, nil)
	e.Tick(ctx(), now.Add(4*time.Minute))
	if _, err := e.Apply(ctx(), "e", "r"); f.restores != 0 || !errors.Is(err, ErrBusy) {
		t.Fatalf("restored %d times beside the rollback; apply: %v", f.restores, err)
	}
	f.deps["rb"].State = domain.DeployActive
	for i := range 2 {
		e.Tick(ctx(), now.Add(time.Duration(5+i)*time.Minute))
	}
	st = e.Status("e", "r")
	if f.restores != 1 || st.DeploymentID != "" || st.Target != "" || !strings.HasSuffix(st.Error, " restored") || strings.Contains(st.Error, willRestore) || st.History[0].Action != "restored" {
		t.Fatalf("restored %d times: %+v", f.restores, st)
	}
}

func TestWindowGateStageAndDatabaseMajor(t *testing.T) {
	// Outside the window an automatic update waits; a gate holds it too.
	e, f := tagSetup(t, Policy{Mode: ModeAuto, Track: TrackMajor, Window: "0 3 * * *", WindowLength: time.Hour})
	night := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	e.Tick(ctx(), night)
	f.tags = append(f.tags, "1.4.0")
	e.check(ctx(), f.svcs[0], e.get(f.svcs[0]), night)
	if st := e.Status("e", "r"); st.Status != StatusWaiting || st.WindowOpens.Hour() != 3 || len(f.deploys) != 0 {
		t.Fatalf("waiting %+v", st)
	}
	f.gate = errors.New("frozen")
	e.Tick(ctx(), night.Add(15*time.Hour+10*time.Minute))
	if st := e.Status("e", "r"); st.Status != StatusWaiting || st.Waiting != "frozen" || len(f.deploys) != 0 {
		t.Fatalf("gated %+v", st)
	}
	f.gate = nil
	e.Tick(ctx(), night.Add(15*time.Hour+20*time.Minute))
	if len(f.deploys) != 1 {
		t.Fatalf("window open, gate clear, but nothing deployed: %+v", e.Status("e", "r"))
	}

	// Stage mode puts the tag in a changeset; skip drops it.
	e, f = tagSetup(t, Policy{Mode: ModeStage, Track: TrackPatch})
	e.Tick(ctx(), time.Now())
	f.tags = append(f.tags, "1.2.4")
	if st, _ := e.Check(ctx(), "e", "r"); st.Status != StatusStaged || st.ChangesetID == "" || f.staged[0] != "app:1.2.4" {
		t.Fatalf("staged %+v", st)
	}
	if st, _ := e.Skip(ctx(), "e", "r", ""); st.ChangesetID != "" || st.Status != StatusSkipped {
		t.Fatalf("skip kept the changeset %+v", st)
	}

	// A database's major version is staged, not applied, unless allowed.
	e, f = tagSetup(t, Policy{Mode: ModeAuto, Track: TrackMajor})
	f.svcs[0].Kind = string(domain.KindDatabase)
	e.Tick(ctx(), time.Now())
	f.tags = append(f.tags, "2.0.0")
	if st, _ := e.Check(ctx(), "e", "r"); st.Status != StatusStaged || len(f.deploys) != 0 {
		t.Fatalf("database major %+v", st)
	}
}
