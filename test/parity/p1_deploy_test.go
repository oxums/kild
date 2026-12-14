package parity

import (
	"net/url"
	"slices"
	"strings"
	"testing"
)

// Rows: Staged changes; Auto building, git integration, external registries;
// Healthchecks, restart policy, teardown, custom start command, resource limits (P1).

func TestStagedEditStaysStaged(t *testing.T) {
	c := item(t, "staged.edit-stays-staged")
	p := newProject(t, c)
	id := p.service(t, "web", nil, nil)
	var doc struct {
		Document struct{ Resources map[string]any }
	}
	c.ok(t, "GET", p.envPath()+"/document", nil, &doc)
	if _, live := doc.Document.Resources[id]; live {
		t.Fatal("a staged service is already in the live document")
	}
	v := p.view(t)
	if v.Changeset == nil || len(v.Changeset.Changes) == 0 {
		t.Fatal("the view has no staged changeset")
	}
	if st := v.res(t, id).Status; st != nil {
		t.Fatalf("a staged service has a status: %+v", st)
	}
	p.apply(t, false, "go live")
	c.ok(t, "GET", p.envPath()+"/document", nil, &doc)
	if _, live := doc.Document.Resources[id]; !live {
		t.Fatal("applying did not put the service in the live document")
	}
	if p.view(t).Changeset != nil {
		t.Fatal("the changeset is still open after applying")
	}
}

func TestStagedReviewDiff(t *testing.T) {
	c := item(t, "staged.review-diff")
	p := newProject(t, c)
	id := p.live(t, "web", nil, map[string]string{"MODE": "old"})
	p.apply(t, false, "base")
	p.setVars(t, id, map[string]string{"MODE": "new"})
	var cs changeset
	c.ok(t, "GET", p.envPath()+"/changeset", nil, &cs)
	for _, ch := range cs.Changes {
		if ch.ResourceID == id && ch.Op == "update" && strings.Contains(ch.Path, "MODE") {
			if !strings.Contains(toJSON(ch.Before), "old") || !strings.Contains(toJSON(ch.After), "new") {
				t.Fatalf("change %+v lacks old and new values", ch)
			}
			return
		}
	}
	t.Fatalf("no update of MODE in %+v", cs.Changes)
}

func TestStagedDiscard(t *testing.T) {
	c := item(t, "staged.discard")
	p := newProject(t, c)
	p.service(t, "keep", nil, nil)
	p.service(t, "drop", nil, nil)
	var cs changeset
	c.ok(t, "GET", p.envPath()+"/changeset", nil, &cs)
	if len(cs.Changes) < 2 {
		t.Fatalf("want two staged changes, got %+v", cs.Changes)
	}
	var drop stagedChange
	for _, ch := range cs.Changes {
		if strings.Contains(ch.Summary, "drop") {
			drop = ch
		}
	}
	c.ok(t, "DELETE", p.envPath()+"/changeset/changes/"+drop.ID, nil, nil)
	c.ok(t, "GET", p.envPath()+"/changeset", nil, &cs)
	for _, ch := range cs.Changes {
		if strings.Contains(ch.Summary, "drop") {
			t.Fatal("the discarded change is still staged")
		}
	}
	if len(cs.Changes) == 0 {
		t.Fatal("discarding one change dropped the others")
	}
	c.ok(t, "DELETE", p.envPath()+"/changeset", nil, nil)
	if v := p.view(t); v.Changeset != nil && len(v.Changeset.Changes) > 0 {
		t.Fatalf("discarding the changeset left %+v", v.Changeset.Changes)
	}
}

func TestStagedApplyWithoutDeploy(t *testing.T) {
	c := item(t, "staged.apply-without-deploy")
	p := newProject(t, c)
	id := p.service(t, "web", nil, nil)
	out := p.apply(t, false, "no deploy")
	if out.Revision < 2 || len(out.Deployments) != 0 {
		t.Fatalf("apply without deploy answered %+v", out)
	}
	if len(p.deployments(t, id)) != 0 {
		t.Fatal("apply without deploy started a deployment")
	}
}

func TestStagedDeployMessage(t *testing.T) {
	c := item(t, "staged.deploy-message")
	p := newProject(t, c)
	id := p.service(t, "web", nil, nil)
	const msg = "parity: ship the web service"
	out := p.apply(t, true, msg)
	if len(out.Deployments) != 1 || out.Deployments[0].ResourceID != id {
		t.Fatalf("apply & deploy answered %+v", out)
	}
	p.waitActive(t, id)
	var feed []struct{ Kind, Text, Message string }
	eventually(t, func() string { return "the activity feed never showed the commit message" }, func() bool {
		c.ok(t, "GET", "/v1/projects/"+p.ID+"/activity", nil, &feed)
		for _, e := range feed {
			if e.Message == msg {
				return true
			}
		}
		return false
	})
}

func TestBuildGitRepo(t *testing.T) {
	c := item(t, "build.git-repo")
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": "storefront", "kind": "service", "source": map[string]string{"repo": "github.com/acme/storefront", "branch": "main"}})
	p.apply(t, true, "build it")
	p.waitStatus(t, id, "building", func(s status) bool { return s.State == "building" || s.State == "deploying" || s.State == "active" })
	p.waitActive(t, id)
	ds := p.deployments(t, id)
	if len(ds) == 0 {
		t.Fatal("no deployment listed")
	}
}

func TestBuildImage(t *testing.T) {
	c := item(t, "build.image")
	p := newProject(t, c)
	id := p.service(t, "nginx", nil, nil)
	p.deployOne(t, id)
	// An image deploys without a build: no build log lines.
	if lines := logs(t, c, id, url.Values{"streams": {"build"}}); len(lines) != 0 {
		t.Errorf("an image service has %d build log lines", len(lines))
	}
}

func TestRunHealthcheck(t *testing.T) {
	c := item(t, "run.healthcheck")
	p := newProject(t, c)
	id := p.service(t, "web", map[string]any{"healthcheckPath": "/health", "healthcheckTimeout": 60}, nil)
	p.deployOne(t, id)
	waitLog(t, c, id, url.Values{"streams": {"system"}}, "health check passed", func(l logLine) bool {
		return strings.Contains(l.Text, "Health check passed")
	})
}

func TestRunRestartPolicy(t *testing.T) {
	item(t, "run.restart-policy")
	unwritten(t)
}

func TestRunCrashReported(t *testing.T) {
	c := item(t, "run.crash-reported")
	p := newProject(t, c)
	id := p.service(t, "web", map[string]any{"restartPolicy": "on-failure"}, nil)
	good := p.deployOne(t, id)
	p.update(t, id, map[string]any{"config": map[string]any{"simulateCrash": true}})
	p.apply(t, true, "this one crashes")
	st := p.waitStatus(t, id, "flagged as a failed deploy", func(s status) bool { return s.LastDeployFailed })
	if st.State != "active" || st.DeploymentID != good.DeploymentID {
		t.Fatalf("the healthy deployment should keep serving: %+v", st)
	}
	var d struct{ Deployment deployment }
	c.ok(t, "GET", "/v1/deployments/"+st.FailedDeploymentID, nil, &d)
	if d.Deployment.State != "crashed" || !strings.Contains(d.Deployment.Message, "Exited with code 1") {
		t.Fatalf("the crashed deployment reads %q: %q", d.Deployment.State, d.Deployment.Message)
	}
}

func TestRunTeardown(t *testing.T) {
	c := item(t, "run.teardown")
	p := newProject(t, c)
	id := p.service(t, "web", map[string]any{"teardownEnabled": true, "drainingSeconds": 1}, nil)
	first := p.deployOne(t, id)
	c.ok(t, "POST", "/v1/resources/"+id+"/redeploy", nil, nil)
	p.waitStatus(t, id, "active on a new deployment", func(s status) bool { return s.State == "active" && s.DeploymentID != first.DeploymentID })
	var old deployment
	eventually(t, func() string { return "the old deployment was never removed: " + old.State }, func() bool {
		var d struct{ Deployment deployment }
		c.ok(t, "GET", "/v1/deployments/"+first.DeploymentID, nil, &d)
		old = d.Deployment
		return old.State == "removed"
	})
	var d struct {
		Transitions []struct{ From, To string }
	}
	c.ok(t, "GET", "/v1/deployments/"+first.DeploymentID, nil, &d)
	if !slices.ContainsFunc(d.Transitions, func(tr struct{ From, To string }) bool { return tr.To == "draining" }) {
		t.Fatalf("the old deployment never drained: %+v", d.Transitions)
	}
}

func TestRunStartCommand(t *testing.T) {
	c := item(t, "run.start-command")
	p := newProject(t, c)
	id := p.service(t, "worker", map[string]any{"startCommand": "bun run start --port $PORT"}, nil)
	p.deployOne(t, id)
	if got := p.view(t).res(t, id).Config["startCommand"]; got != "bun run start --port $PORT" {
		t.Fatalf("startCommand is %v after deploying", got)
	}
}

func TestRunResourceLimits(t *testing.T) {
	c := item(t, "run.resource-limits")
	p := newProject(t, c)
	id := p.service(t, "web", map[string]any{"cpuLimit": 1.5, "memoryLimit": 512 << 20}, nil)
	p.deployOne(t, id)
	cfg := p.view(t).res(t, id).Config
	if cfg["cpuLimit"] != 1.5 || cfg["memoryLimit"] != float64(512<<20) {
		t.Fatalf("limits after deploying: cpu %v memory %v", cfg["cpuLimit"], cfg["memoryLimit"])
	}
}

func TestRunConfigValidation(t *testing.T) {
	c := item(t, "run.config-validation")
	p := newProject(t, c)
	for _, bad := range []map[string]any{{"healthcheckPath": "health"}, {"cpuLimit": 0.1}, {"cpuLimit": 64}, {"memoryLimit": 1024}, {"restartPolicy": "sometimes"}} {
		t.Run(toJSON(bad), func(t *testing.T) {
			c.fails(t, 422, "", "POST", p.envPath()+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
				"name": "bad", "kind": "service", "source": map[string]string{"image": "nginx:1"}, "config": bad}})
		})
	}
}
