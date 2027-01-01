package backup

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// A restore backs up what runs and makes its copy for the image that runs: it
// does not start while a deployment, an upgrade or a move changes either.
func TestRestoreNotBeside(t *testing.T) {
	r := newRig(t)
	b := r.backup()
	start := func(env *domain.Environment, purpose string) error {
		t.Helper()
		rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, TargetEnvironmentID: env.ID, Purpose: purpose})
		if err == nil {
			_, err = r.svc.Abort(r.ctx, rs.ID)
		}
		return err
	}
	refused := func(err error, code string, status int, words ...string) {
		t.Helper()
		var p *Problem
		if !errors.As(err, &p) || p.Code != code || p.Why == "" || p.Fix == "" {
			t.Fatalf("got %v, want %s", err, code)
		}
		got, _, _, _ := p.Problem()
		if got != status || errors.Is(err, store.ErrConflict) != (status == 409) {
			t.Fatalf("%s answers %d", code, got)
		}
		for _, w := range words {
			if !strings.Contains(p.What+" "+p.Why+" "+p.Fix, w) {
				t.Fatalf("%q does not say %q", p.What+" "+p.Why+" "+p.Fix, w)
			}
		}
	}
	deployment := func(env *domain.Environment, resID string, state domain.DeploymentState) (over func()) {
		t.Helper()
		d := &domain.Deployment{EnvironmentID: env.ID, ResourceID: resID, Revision: 1, State: state}
		must(t, r.st.CreateDeployment(r.ctx, d))
		return func() {
			t.Helper()
			_, err := r.st.TransitionDeployment(r.ctx, d.ID, state, domain.DeployCancelled, "", "")
			must(t, err)
		}
	}

	for _, state := range []domain.DeploymentState{domain.DeployQueued, domain.DeployBuilding, domain.DeployDeploying} {
		over := deployment(r.staging, r.dbID, state)
		refused(start(r.staging, ""), "deploying", 409, "db is being deployed", string(state), `kild service "db" deployments abort`)
		refused(r.svc.Busy(r.ctx, r.staging.ID, r.volID), "deploying", 409) // its volume, which is what it writes to
		must(t, start(r.prod, ""))                                          // another environment's
		over()
		must(t, start(r.staging, ""))
	}
	// One that waits for an approval changes nothing, and can wait for days.
	over := deployment(r.staging, r.dbID, domain.DeployWaiting)
	must(t, start(r.staging, ""))
	over()

	// A test restores into a volume of its own. A lost machine never ends its deployment, and the restore is the way out.
	over = deployment(r.prod, r.dbID, domain.DeployDeploying)
	refused(start(r.prod, ""), "deploying", 409)
	must(t, start(r.prod, PurposeTest))
	r.svc.o.Lost = func(context.Context, string, string) string { return "n2 is gone" }
	must(t, start(r.prod, ""))
	r.svc.o.Lost = nil
	over()

	// The first deployment on its way is no reason to give up; none at all is.
	head, err := r.st.GetRevision(r.ctx, r.staging.ID, 0)
	must(t, err)
	fresh := &domain.Environment{ProjectID: r.prod.ProjectID, Name: "branch"}
	must(t, r.st.CreateEnvironment(r.ctx, fresh, head.Document))
	refused(start(fresh, ""), "not_deployed", 422)
	over = deployment(fresh, r.dbID, domain.DeployQueued)
	refused(start(fresh, ""), "deploying", 409)
	over()

	// A move takes the volume away.
	move := func(state string) {
		t.Helper()
		m := deploy.Move{ID: "mov_1", EnvironmentID: r.staging.ID, VolumeID: r.volID, Volumes: []deploy.MoveVolume{{ID: r.volID}}, FromName: "n1", ToName: "n2", State: state}
		scope := "volume.move.live"
		if !m.Live() {
			scope = "volume.move.done"
		}
		raw, _ := json.Marshal(m)
		must(t, r.st.PutRecord(r.ctx, &store.Record{Kind: deploy.KindMove, ID: m.ID, Scope: scope, ScopeID: r.staging.ID, Data: raw}))
	}
	move(deploy.MoveCopying)
	refused(start(r.staging, ""), "volume_moving", 409, "pgdata", "from n1 to n2", `kild volumes move "pgdata" --cancel`)
	refused(r.svc.Busy(r.ctx, r.staging.ID, r.volID), "volume_moving", 409)
	must(t, start(r.prod, ""))
	move(deploy.MoveDone)
	must(t, start(r.staging, ""))

	// An upgrade, or a change of the database's group, says so itself. It is asked for the database, whichever part of it is the target.
	r.asGroup(r.staging, "CREATE DATABASE other;\n")
	head, err = r.st.GetRevision(r.ctx, r.staging.ID, 0)
	must(t, err)
	changing := errors.New("being changed")
	r.svc.o.Changing = func(_ context.Context, _ store.Ops, envID, resID string) error {
		if envID == r.staging.ID && resID == r.dbID {
			return changing
		}
		return nil
	}
	if err := start(r.staging, ""); !errors.Is(err, changing) {
		t.Fatalf("got %v", err)
	}
	must(t, start(r.prod, ""))
	for id, res := range head.Document.Resources {
		if err := r.svc.Busy(r.ctx, r.staging.ID, id); !errors.Is(err, changing) {
			t.Fatalf("%s: got %v", res.Name, err)
		}
	}
}

// A dump runs a command in the database's container. One that is paused while it
// sleeps is woken first (deploy.Engine.Thaw), and a backup that could not says so.
func TestDumpWakesAPausedDatabase(t *testing.T) {
	r := newRig(t)
	var woken []string
	r.svc.o.Thaw = func(_ context.Context, d *domain.Deployment) (*domain.Deployment, error) {
		woken = append(woken, d.ResourceID)
		return d, nil
	}
	r.backup()
	if len(woken) == 0 || woken[0] != r.dbID {
		t.Fatalf("woken: %v", woken)
	}
	r.svc.o.Thaw = func(context.Context, *domain.Deployment) (*domain.Deployment, error) {
		return nil, errors.New("it sleeps on a schedule")
	}
	b, _, err := r.svc.BackupNow(r.ctx, Request{EnvironmentID: r.prod.ID, ResourceID: r.dbID, Note: "asleep"})
	must(t, err)
	_ = r.svc.Run(r.ctx, b)
	b, err = r.st.GetBackup(r.ctx, b.ID)
	must(t, err)
	if b.State != store.BackupFailed || b.Error == nil || b.Error.Code != "did_not_wake" || !strings.Contains(b.Error.Why, "it sleeps on a schedule") || b.Error.Fix == "" {
		t.Fatalf("%s: %+v", b.State, b.Error)
	}
}
