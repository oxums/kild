package functions

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// TestPausedFunctionRunsNothing (D128): a paused function is not invoked,
// says why (resume it), and a scheduled firing during the pause is skipped
// without booking the next one (the reconcile books it again on resume).
func TestPausedFunctionRunsNothing(t *testing.T) {
	ctx := store.WithActor(context.Background(), "usr_t")
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	if err := st.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	r := &domain.Resource{Kind: domain.KindFunction, Name: "fn"}
	sp := Starter("fn", true, "", false, "")
	sp.Schedules = []Schedule{{Cron: "* * * * *"}}
	if err := Put(r, sp); err != nil {
		t.Fatal(err)
	}
	doc := domain.NewDocument()
	doc.Resources["res_fn"] = r
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	if err := st.CreateEnvironment(ctx, e, doc); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(deploy.Snapshot{Resource: r, ProjectID: p.ID})
	if err := st.CreateDeployment(ctx, &domain.Deployment{EnvironmentID: e.ID, ResourceID: "res_fn", Revision: 1, State: domain.DeployPaused, Snapshot: raw}); err != nil {
		t.Fatal(err)
	}
	s := &Service{Store: st, Config: cfg, Log: slog.New(slog.DiscardHandler)}

	_, err = s.Invoke(ctx, e.ID, "res_fn", Request{Trigger: TriggerHTTP})
	if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "paused") || !strings.Contains(err.Error(), "resume") {
		t.Errorf("invoking a paused function: %v, want a conflict saying it is paused and how to resume", err)
	}
	args, _ := json.Marshal(schedArgs{Env: e.ID, Res: "res_fn", Project: p.ID, Cron: "* * * * *", At: time.Now()})
	if err := s.scheduleJob(ctx, &domain.Job{ID: "job_1", Args: args}); err != nil {
		t.Errorf("a firing while paused: %v, want skipped", err)
	}
	if jobs, err := st.ListJobs(ctx, store.JobFilter{}, store.Page{Limit: 10}); err != nil || len(jobs.Items) != 0 {
		t.Errorf("a firing while paused booked %d jobs (%v): the schedule must wait for resume", len(jobs.Items), err)
	}
}
