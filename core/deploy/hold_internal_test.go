package deploy

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// TestTokensOfTheService: an old version starts with the token that the version that serves has, or one that is on its
// way. What a version has or lacks that broke at its start, has not passed its gates, or has ended does not count.
func TestTokensOfTheService(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: config.NewResolver(config.NewMemStore(), nil)})
	must(err)
	t.Cleanup(func() { _ = st.Close() })
	icon := domain.Icon{Kind: domain.IconLucide, Value: "box"}
	ws := &domain.Workspace{Name: "Team"}
	must(st.CreateWorkspace(ctx, ws, ""))
	proj := &domain.Project{WorkspaceID: ws.ID, Name: "shop", Icon: icon}
	must(st.CreateProject(ctx, proj))
	env := &domain.Environment{ProjectID: proj.ID, Name: "production"}
	must(st.CreateEnvironment(ctx, env, domain.NewDocument()))
	e := &Engine{st: st, cfg: config.NewResolver(config.NewMemStore(), nil)}

	token := func(gen int64) string {
		return dataapi.Mint(dataapi.Key{ID: "one", Secret: []byte("key")}, "res_cache", gen, []string{dataapi.VerbRead, dataapi.VerbWrite})
	}
	older, old, now := token(0), token(1), token(2)
	type version struct {
		state domain.DeploymentState
		has   string
	}
	for i, c := range []struct {
		name string
		l    []version // the newest one last
		want string
	}{
		{"it serves", []version{{domain.DeployRemoved, ""}, {domain.DeployActive, now}}, now},
		{"it sleeps", []version{{domain.DeploySleeping, now}}, now},
		{"it gave the store up", []version{{domain.DeployRemoved, now}, {domain.DeployActive, ""}}, old},
		{"it is about to give the store up", []version{{domain.DeployActive, now}, {domain.DeployBuilding, ""}}, now},
		{"the next one is on its way with the new one", []version{{domain.DeployActive, old}, {domain.DeployBuilding, now}}, now},
		{"it goes back to one with an older one", []version{{domain.DeployActive, now}, {domain.DeployDeploying, older}}, now},
		{"one without the store broke at its start", []version{{domain.DeployActive, now}, {domain.DeployCrashed, ""}}, now},
		{"one with the store broke at its start", []version{{domain.DeployActive, ""}, {domain.DeployCrashed, now}}, old},
		{"one with the store waits for an approval", []version{{domain.DeployActive, ""}, {domain.DeployWaiting, now}}, old},
		{"nobody has asked yet whether one with the store needs an approval", []version{{domain.DeployActive, ""}, {domain.DeployQueued, now}}, old},
		{"it has crashed", []version{{domain.DeployCrashed, ""}, {domain.DeployCrashed, now}}, now},
		{"it has crashed, and had given the store up", []version{{domain.DeployCrashed, now}, {domain.DeployCrashed, ""}}, old},
		{"nothing of it is left", []version{{domain.DeployRemoved, now}}, old},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := fmt.Sprintf("res_%d", i)
			for _, v := range c.l {
				snap, err := json.Marshal(Snapshot{ProjectID: proj.ID, Env: map[string]string{"URL": "redis://:" + v.has + "@kv"}})
				must(err)
				must(st.CreateDeployment(ctx, &domain.Deployment{EnvironmentID: env.ID, ResourceID: res, State: v.state, Snapshot: snap}))
			}
			d := &domain.Deployment{ID: "dep_old", EnvironmentID: env.ID, ResourceID: res, State: domain.DeployDraining, Step: stepWaking}
			got, err := e.openEnv(ctx, d, map[string]string{"KV": "a " + old + "/b"}, nil)
			if err != nil || got["KV"] != "a "+c.want+"/b" {
				t.Errorf("it starts with %q, %v", got["KV"], err)
			}
		})
	}
}
