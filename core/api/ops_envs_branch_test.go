package api_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
)

// A database is copied from another environment by a backup when its volume
// can't be cloned. The backup can be ready before the copy's first deployment
// is, and the restore waits for that instead of giving up.
func TestBranchWaitsForItsFirstDeployment(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	h.set("envs.life.poll", 1000)
	owner := h.setupOwner()
	p := owner.project("dbs")
	envID := p.Environment.ID
	env := "/v1/environments/" + envID
	var tpl stagedTemplate
	owner.ok("POST", env+"/templates/deploy", map[string]any{"templateId": "postgres", "values": map[string]string{"VERSION": "16"}}, &tpl)
	pg := tpl.IDs["postgres"]
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)

	ctx := store.WithActor(context.Background(), "system")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	b := &store.Backup{ProjectID: p.Project.ID, EnvironmentID: envID, ResourceID: pg, ResourceName: "Postgres", Method: "dump", Engine: "postgres", EngineVersion: "16.1", State: store.BackupSucceeded, Trigger: "branch"}
	must(h.st.CreateBackup(ctx, b))
	first := &domain.Deployment{EnvironmentID: envID, ResourceID: pg, Revision: 2, State: domain.DeployBuilding}
	must(h.st.CreateDeployment(ctx, first))
	_, err := jobs.Enqueue(ctx, h.st, h.cfg, "envs.branch.finish", map[string]any{"environmentId": envID, "resourceId": pg, "sourceEnvironmentId": envID, "sourceResourceId": pg,
		"backupId": b.ID, "deadline": time.Now().Add(time.Hour)})
	must(err)
	restores := func() int {
		t.Helper()
		l, err := h.st.ListRestores(ctx, store.RestoreFilter{EnvironmentID: envID}, store.Page{Limit: 10})
		must(err)
		return len(l.Items)
	}
	waits := func() bool { // the first look is over, and the next one is booked
		t.Helper()
		l, err := h.st.ListJobs(ctx, store.JobFilter{Kinds: []string{"envs.branch.finish"}}, store.Page{Limit: 10})
		must(err)
		if len(l.Items) < 2 {
			return false
		}
		var a struct{ RestoreID string }
		must(json.Unmarshal(l.Items[0].Args, &a))
		return a.RestoreID == "" && restores() == 0
	}
	eventually(t, "it waits for the deployment", waits)
	owner.ok("POST", "/v1/resources/"+pg+"/redeploy", nil, nil)
	_, _ = h.st.TransitionDeployment(ctx, first.ID, domain.DeployBuilding, domain.DeployCancelled, "", "") // nothing builds it; the new one may have ended it already
	eventually(t, "the restore starts", func() bool { return restores() == 1 })
}
