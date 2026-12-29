package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"

	"connectrpc.com/connect"
)

// then writes down what production's database ran as, the way a deployment does.
func (r *rig) then() *domain.Deployment {
	r.t.Helper()
	res := &domain.Resource{Kind: domain.KindService, Name: "db", Volumes: []domain.VolumeAttachment{{Volume: r.volID, MountPath: "/var/lib/postgresql/data"}}, Spec: json.RawMessage(`{"source":{"image":"postgres:17"}}`)}
	snap, _ := json.Marshal(deploy.Snapshot{Resource: res, Image: "postgres:17", Bindings: map[string]string{"c": "c1", "v": "v1"}, Env: map[string]string{"POSTGRES_PASSWORD": "pw-then"},
		Volumes: []deploy.Mount{{VolumeID: r.volID, Name: "pgdata", MountPath: "/var/lib/postgresql/data", SizeBytes: 5 << 30}}})
	d := &domain.Deployment{EnvironmentID: r.prod.ID, ResourceID: r.dbID, Revision: 1, State: domain.DeployRemoved, Snapshot: snap}
	must(r.t, r.st.CreateDeployment(r.ctx, d))
	return d
}

func (r *rig) vol(key string) []byte {
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	if v := r.host.vols[key]; v != nil {
		return bytes.Clone(v.files["pgdata"])
	}
	return nil
}

// A run's restore: the database and even its volume are not in the project any
// more, the environment it is for does not exist yet, and Kild dies in every step.
// The volume it named has the data, and what runs is not touched.
func TestTravelRestore(t *testing.T) {
	r := newRig(t)
	b, d := r.backup(), r.then()
	head, err := r.st.GetRevision(r.ctx, r.prod.ID, 0)
	must(t, err)
	_, err = r.st.AppendRevision(r.ctx, r.prod.ID, head.Number, domain.NewDocument(), "deleted")
	must(t, err)
	live := deploy.VolumeKey(r.prod.ID, r.volID)
	for _, op := range []string{"", "create", "apply", "exec:restore", "exec:facts", "delete"} {
		t.Run(firstOf(op, "no crash"), func(t *testing.T) {
			q := Travel{ID: domain.NewID("rst"), BackupID: b.ID, EnvironmentID: r.prod.ID, ResourceID: r.dbID, DeploymentID: d.ID,
				IntoEnvironmentID: "env_new", IntoResourceID: r.dbID, IntoVolumeID: domain.NewID(domain.PrefixResource)}
			key := deploy.VolumeKey(q.IntoEnvironmentID, q.IntoVolumeID)
			rs, err := r.svc.StartTravel(r.ctx, q)
			must(t, err)
			if op != "" {
				ctx, cancel := context.WithCancel(r.ctx)
				r.host.mu.Lock()
				r.host.crashAt, r.host.onCrash = op, cancel
				r.host.mu.Unlock()
				if err := r.svc.RunRestore(ctx, rs); err == nil || r.host.crashAt != "" {
					t.Fatalf("crash at %s: %v, not reached: %q", op, err, r.host.crashAt)
				}
				cancel()
			}
			rs, err = r.svc.StartTravel(r.ctx, q) // Kild started again: the run asks once more
			must(t, err)
			must(t, r.svc.RunRestore(r.ctx, rs))
			rs, err = r.st.GetRestore(r.ctx, q.ID)
			must(t, err)
			if rs.State != store.RestoreReady || rs.StagedVolumeID != q.IntoVolumeID || rs.PreRestoreBackupID != "" {
				t.Fatalf("%s %+v %+v", rs.State, rs.Error, rs.Steps)
			}
			if !bytes.Equal(r.vol(key), r.sourceDB) || !bytes.Equal(r.vol(live), r.sourceDB) {
				t.Fatalf("the copy holds %q, live %q", r.vol(key), r.vol(live))
			}
			if l := r.leftovers(); len(l) > 0 {
				t.Fatalf("left: %v", l)
			}
			// It is the run's: nobody ends it by hand.
			_, err1 := r.svc.Swap(r.ctx, q.ID, "db", "usr_test")
			_, err2 := r.svc.Abort(r.ctx, q.ID)
			_, err3 := r.svc.Resume(r.ctx, q.ID)
			if !errors.Is(err1, store.ErrConflict) || !errors.Is(err2, store.ErrConflict) || !errors.Is(err3, store.ErrConflict) {
				t.Fatalf("by hand: %v, %v, %v", err1, err2, err3)
			}
			if op == "" { // handed over: ending it again leaves the volume alone
				must(t, r.svc.EndTravel(r.ctx, q.ID, true))
				must(t, r.svc.EndTravel(r.ctx, q.ID, false))
				if r.vol(key) == nil {
					t.Fatal("a volume that was handed over is deleted")
				}
				return
			}
			must(t, r.svc.EndTravel(r.ctx, q.ID, false))
			must(t, r.svc.EndTravel(r.ctx, q.ID, false))
			if r.vol(key) != nil || r.vol(live) == nil {
				t.Fatal("ending it left its volume, or took the live one")
			}
		})
	}
}

// opened stands for core/pitr: it only runs the check.
type opened struct {
	PITR
	set map[string]string
	err error
}

func (o *opened) Try(_ context.Context, _ *Live, _ *Workload, _ string, set map[string]string, check func() error) error {
	o.set = set
	return errors.Join(o.err, check())
}

// A cloned database is started once before it takes the place of the one that runs.
func TestCheckCopy(t *testing.T) {
	r := newRig(t)
	d := r.then()
	pg := &opened{}
	r.svc.SetPITR(pg)
	v, _ := r.svc.comps.Volume("v1")
	_, err := v.Create(r.ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: "clone"}}))
	must(t, err)
	r.host.vols["clone"].files["pgdata"] = []byte("CREATE DATABASE then;")
	q := CopyCheck{Owner: "ttr-1", ID: "kcc-1", EnvironmentID: r.prod.ID, ResourceID: r.dbID, DeploymentID: d.ID, Volumes: map[string]string{r.volID: "clone"}}
	free := func() {
		t.Helper()
		if l := r.leftovers(); len(l) > 0 || r.host.vols["clone"].lease != "" {
			t.Fatalf("left behind: %v, lease %q", l, r.host.vols["clone"].lease)
		}
	}
	found, err := r.svc.CheckCopy(r.ctx, q)
	if err != nil || found != "postgres,then" || slices.Contains(r.host.scripts, pgEngine.Post) {
		t.Fatalf("%q %v", found, err)
	}
	free()
	// "Only the data": today's password goes into the data.
	q.Login = true
	if _, err := r.svc.CheckCopy(r.ctx, q); err != nil || !slices.Contains(r.host.scripts, pgEngine.Post) {
		t.Fatalf("the password was not set: %v", err)
	}
	pg.err = NewProblem("copy_not_ready", "It did not start", "PANIC", "", nil)
	if _, err := r.svc.CheckCopy(r.ctx, q); AsProblem(err, "", "").Code != "copy_not_ready" {
		t.Fatalf("a database that does not start: %v", err)
	}
	free()
	q.Volumes = nil
	if _, err := r.svc.CheckCopy(r.ctx, q); AsProblem(err, "", "").Code != "copy_incomplete" {
		t.Fatalf("without its volume: %v", err)
	}
}

func TestCommandSettings(t *testing.T) {
	got := commandSettings(`postgres -c shared_preload_libraries='timescaledb, pg_cron' --max_prepared_transactions=50 -c work_mem=8MB`)
	if len(got) != 2 || got["shared_preload_libraries"] != "timescaledb, pg_cron" || got["max_prepared_transactions"] != "50" {
		t.Fatalf("%q", got)
	}
}
