package main

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

// An older version that is kept for its runs: kild workflows lists it, and what only it has. A service's deployments
// call it kept, its runs are moved together, and the question before the service is deleted counts them.
func TestKeptVersions(t *testing.T) {
	const bulk = "POST /v1/projects/prj_1/workflows/runs/bulk"
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/tree": rawReply(`{"projects":[{"id":"prj_2","name":"blog"},{"id":"prj_1","name":"shop"}],"environments":[{"id":"env_1","projectId":"prj_1","name":"production"}],
			"resources":[{"id":"res_1","environmentId":"env_1","kind":"service","name":"api"}]}`),
		"GET /v1/deployments/dep_b":             rawReply(`{"deployment":{"id":"dep_b","environmentId":"env_1"}}`),
		"GET /v1/projects/prj_1/workflows/runs": rawReply(`{"items":[]}`),
		"GET /v1/projects/prj_1/workflows": rawReply(`{"enabled":true,"workflows":[
			{"environmentId":"env_1","serviceId":"res_1","serviceName":"api","name":"signup","old":true,"events":[],"schedules":[],"counts":{"running":1,"waiting":2,"paused":1,"stopped":0,"failed":0},"last":[]}],"versions":[
			{"environmentId":"env_1","serviceName":"api","deploymentId":"dep_b","commitSha":"0a1b2c3d4e","state":"asleep","runs":3,"undecided":1},
			{"environmentId":"env_1","serviceName":"api","deploymentId":"dep_a","title":"First try","state":"awake","runs":1,"undecided":1,"endsAt":"2027-01-03T10:00:00Z","unreachable":"Nothing answers on port 8080"}]}`),
		"GET /v1/resources/res_1/deployments": rawReply(`[{"id":"dep_c","state":"active","title":"Newest"},{"id":"dep_b","state":"draining","step":"held","title":"Older"},{"id":"dep_z","state":"draining","step":"overlap","title":"Leaves"}]`),
		bulk:                                  rawReply(`{"count":3,"changed":3}`),
	})
	b := quietly(t)
	t.Chdir(t.TempDir())
	t.Setenv("KILD_CLI_CONFIG", filepath.Join(t.TempDir(), "cli.json"))
	defer func() { loadedConfig = nil; root.SetArgs(nil) }()
	run := func(args ...string) string {
		t.Helper()
		b.Reset()
		loadedConfig = nil
		cmd, _, err := root.Find(args)
		if err != nil {
			t.Fatal(err)
		}
		cmd.SetContext(t.Context()) // cobra keeps the first run's context, which has ended
		root.SetArgs(append(args, "--server", f.srv.URL, "--token", "kild_pat_test"))
		if err := root.Execute(); err != nil {
			t.Fatal(args, err)
		}
		return b.String()
	}
	out := run("workflows", "--project", "shop")
	for _, want := range []string{"signup", "only an older version has it", "0a1b2c3", "production/api", "3 runs, 1 paused or stopped", "asleep, for its runs", "dep_b", "First try", "awake, for its runs, until ", "Nothing answers on port 8080", "--deployment <id>"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "No workflows here yet") {
		t.Errorf("runs go on, and it says there are none:\n%s", out)
	}
	kept := map[string]bool{}
	for _, l := range strings.Split(run("service", "deployments", "api"), "\n") {
		if name := strings.Fields(l); len(name) > 2 {
			kept[name[2]] = strings.Contains(l, "kept")
		}
	}
	if len(kept) < 3 || kept["Newest"] || !kept["Older"] || kept["Leaves"] {
		t.Errorf("kept are %v in\n%s", kept, b)
	}
	loadedConfig = nil // a rollback offers the kept one first, not the one before it
	root.SetArgs([]string{"service", "rollback", "api", "--server", f.srv.URL, "--token", "kild_pat_test"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "dep_b (Older)") {
		t.Errorf("a rollback says %v", err)
	}
	loadedConfig = nil
	root.SetArgs([]string{"service", "delete", "api", "--server", f.srv.URL, "--token", "kild_pat_test"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "with 4 workflow runs in progress") {
		t.Errorf("before the service is deleted it asks %v", err)
	}
	if out := run("workflows", "move", "--all", "--deployment", "dep_b", "--project", "shop", "--yes"); !strings.Contains(out, "3 runs moved to the current version") || f.count(bulk) != 2 {
		t.Errorf("%d requests, and it says\n%s", f.count(bulk), out)
	}
	if got := f.body(t, bulk); got["deployment"] != "dep_b" || got["action"] != "move" || got["dryRun"] != nil {
		t.Errorf("it asked for %v", got)
	}
	workflows, _, _ := root.Find([]string{"workflows"})
	_ = workflows.PersistentFlags().Set("project", "") // as messages name these commands, outside of any folder of the project
	if out := run("workflows", "runs", "--deployment", "dep_b"); !strings.Contains(out, "No such runs in shop/production") {
		t.Errorf("the runs of a deployment:\n%s", out)
	}
	if out := run("workflows", "pause", "--all", "--service", "res_1", "--yes"); !strings.Contains(out, "3 runs paused") {
		t.Errorf("the runs of a service:\n%s", out)
	}
	for _, step := range []string{"overlap", "finishing", "held", "waking", "awake", "ending"} { // each way to stand has its words
		d := &domain.Deployment{State: domain.DeployDraining, Step: step}
		if at := deploy.Standing(d); workflowKept[at] == "" {
			t.Errorf("%s is %q, which is not explained", step, at)
		}
		if here := (&apiDeployment{State: "draining", Step: step}).kept(); here != deploy.Kept(d) {
			t.Errorf("%s: kept is %v here and %v for the server", step, here, !here)
		}
	}
}
