package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

// Following a run prints each step and each failed try once, and the command fails when the run does.
func TestFollowWorkflow(t *testing.T) {
	b := quietly(t)
	const try = `{"at":"2026-12-28T10:00:01Z","error":{"message":"no answer from the bank"}}`
	polls := []string{
		`{"id":"run_1","status":"running","timeline":[]}`,
		`{"id":"run_1","status":"running","timeline":[{"position":1,"name":"charge","kind":"run","state":"open","tries":[` + try + `]}]}`,
		`{"id":"run_1","status":"running","timeline":[{"position":1,"name":"charge","kind":"run","state":"open","tries":[` + try + `]}]}`,
		`{"id":"run_1","status":"running","timeline":[{"position":1,"name":"charge","kind":"run","state":"done","result":{"id":7},"tries":[` + try + `]}]}`,
		`{"id":"run_1","status":"failed","endedAt":"2026-12-28T10:00:09Z","error":{"name":"TypeError","message":"no address"},"timeline":[
			{"position":1,"name":"charge","kind":"run","state":"done","result":{"id":7},"tries":[` + try + `]},
			{"position":2,"name":"send","kind":"run","state":"failed","error":{"name":"TypeError","message":"no address"},"tries":[{"at":"2026-12-28T10:00:08Z","error":{"name":"TypeError","message":"no address"}}]}]}`,
	}
	n := 0
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/prj_1/workflows/runs/run_1" {
			t.Errorf("asked for %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(polls[min(n, len(polls)-1)]))
		n++
	})
	err := (&scope{c: c}).followToEnd(t.Context(), "prj_1", "run_1", time.Millisecond)
	if errCode(err) != "run_failed" || !strings.Contains(err.Error(), "TypeError: no address") {
		t.Errorf("it ends with %v", err)
	}
	for _, want := range []string{"no answer from the bank", `{"id":7}`, "TypeError: no address"} {
		if got := strings.Count(b.String(), want); got != 1 {
			t.Errorf("%d times %q in\n%s", got, want, b)
		}
	}
}

func TestWorkflowArguments(t *testing.T) {
	file := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(file, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ arg, want, why string }{
		{"", "", ""}, {`{"b":2}`, `{"b":2}`, ""}, {"-", `"piped"`, ""}, {"@" + file, `{"a":1}`, ""},
		{"{b:2}", "", "Shells take quotes away"}, {"@" + file + "x", "", "data.jsonx"},
	} {
		got, err := workflowData(c.arg, strings.NewReader(`"piped"`))
		if string(got) != c.want || (err == nil) != (c.why == "") || err != nil && !strings.Contains(err.(*cliError).Why, c.why) {
			t.Errorf("--data %s: %s, %v", c.arg, got, err)
		}
	}
	r := apiWorkflowRunView{Timeline: []apiWorkflowStep{{Position: 1, Name: "a"}, {Position: 2, Name: "7"}, {Position: 5, Name: "last"}}}
	for step, want := range map[string]int{"a": 1, "7": 2, "2": 2, "0": 0, "5": 5} { // a name comes before a number, and after a retry there are holes
		if got, err := r.position(step); got != want || err != nil {
			t.Errorf("step %s is number %d, want %d (%v)", step, got, want, err)
		}
	}
	for _, step := range []string{"b", "3"} {
		if _, err := r.position(step); err == nil || !strings.Contains(err.(*cliError).Why, "1 a, 2 7, 5 last") {
			t.Errorf("a step that is not there: %v", err)
		}
	}
}

// --limit is not held to one page of the API, and says when there is more.
func TestWorkflowRunPages(t *testing.T) {
	const have = 450
	var asked []string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, q.Get("limit")+" "+q.Get("before"))
		n, from := 50, have
		if q.Get("limit") != "" {
			_, _ = fmt.Sscan(q.Get("limit"), &n)
		}
		if q.Get("before") != "" {
			_, _ = fmt.Sscan(strings.TrimPrefix(q.Get("before"), "run_"), &from)
		}
		out := map[string]any{}
		var items []map[string]any
		for i := from - 1; i >= 0 && len(items) < n; i-- {
			items = append(items, map[string]any{"id": fmt.Sprintf("run_%d", i)})
		}
		if out["items"] = items; from-n > 0 {
			out["next"] = items[len(items)-1]["id"]
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	for _, x := range []struct {
		limit, want int
		next, asked string
	}{
		{0, 50, "run_400", " "},
		{10, 10, "run_440", "10 "},
		{420, 420, "run_30", "200 ,200 run_250,20 run_50"},
		{1000, 450, "", "200 ,200 run_250,200 run_50"},
	} {
		asked = nil
		l, next, err := (&scope{c: c}).workflowRuns(t.Context(), "prj_1", url.Values{}, x.limit)
		if err != nil || len(l) != x.want || next != x.next || strings.Join(asked, ",") != x.asked {
			t.Errorf("--limit %d: %d runs, next %q, asked %q, %v", x.limit, len(l), next, asked, err)
		}
		if n := len(l); !strings.Contains(string(l[n-1]), fmt.Sprintf(`"run_%d"`, have-n)) {
			t.Errorf("--limit %d ends with %s", x.limit, l[n-1])
		}
	}
}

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
