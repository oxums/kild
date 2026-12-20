package parity

import (
	"strings"
	"testing"
)

// P3b release (D196): blue-green and canary releases through the public API
// on the dev instance's fake router.

type rolloutView struct {
	ID, Stable, Strategy, State, Message, Reason, Error string
	Step, Weight, Target, CanaryReplicas                int
	Steps                                               []struct{ Weight float64 }
}

// releaseProject is a project whose service runs v1 with a canary release
// configured for the next deploy, its settings sped up for a test.
func releaseProject(t *testing.T, c *client, release map[string]any, settings map[string]any) (project, string, string) {
	t.Helper()
	p := newProject(t, c)
	for k, v := range map[string]any{"release.step.min_duration": 1000, "release.analysis.interval": 1000} {
		c.ok(t, "PUT", "/v1/config/project/"+k+"?id="+p.ID, map[string]any{"value": v}, nil)
	}
	for k, v := range settings {
		c.ok(t, "PUT", "/v1/config/project/"+k+"?id="+p.ID, map[string]any{"value": v}, nil)
	}
	host := strings.ToLower("rel-" + p.ID[len(p.ID)-6:] + ".kild.localhost")
	web := p.service(t, "web", map[string]any{"replicas": 2, "domains": []map[string]any{{"kind": "generated", "host": host, "port": 8080}}}, nil)
	p.deployOne(t, web)
	v1 := p.deployments(t, web)[0].ID
	p.update(t, web, map[string]any{"config": map[string]any{"release": release}})
	return p, web, v1
}

// newRelease deploys the service again and returns the new deployment's id.
// (config.release has no runtime effect, so staging it applied it at once.)
func newRelease(t *testing.T, c *client, web string) string {
	t.Helper()
	var d struct{ ID string }
	c.ok(t, "POST", "/v1/resources/"+web+"/redeploy", nil, &d)
	if d.ID == "" {
		t.Fatal("redeploying started no deployment")
	}
	return d.ID
}

func waitRollout(t *testing.T, c *client, id, want string, ok func(rolloutView) bool) rolloutView {
	t.Helper()
	var r rolloutView
	eventually(t, func() string {
		return "release " + id + " never " + want + "; last " + r.State + ": " + r.Message + " " + r.Error
	}, func() bool {
		return c.call("GET", "/v1/deployments/"+id+"/rollout", nil, &r) == nil && ok(r)
	})
	return r
}

func TestReleaseCanaryWalks(t *testing.T) {
	c := item(t, "release.canary-done")
	p, web, v1 := releaseProject(t, c, map[string]any{"strategy": "canary",
		"steps": []map[string]any{{"weight": 20, "duration": 2}, {"weight": 50, "duration": 2}, {"weight": 80, "duration": 2}}}, nil)
	v2 := newRelease(t, c, web)
	r := waitRollout(t, c, v2, "at its first step", func(r rolloutView) bool { return r.Weight == 200 })
	if r.Stable != v1 || r.Strategy != "canary" || r.CanaryReplicas != 1 {
		t.Errorf("first step %+v: want next to %s with 1 of 2 replicas", r, v1)
	}
	seen := map[int]bool{}
	waitRollout(t, c, v2, "done", func(r rolloutView) bool { seen[r.Weight] = true; return r.State == "done" })
	if !seen[500] && !seen[800] {
		t.Errorf("shares seen %v: want the middle steps", seen)
	}
	eventually(t, func() string { return v1 + " was not removed after the release" }, func() bool {
		for _, d := range p.deployments(t, web) {
			if d.ID == v1 {
				return d.State == "removed"
			}
		}
		return false
	})
	// An action on a finished release says why it cannot.
	if pr := c.fails(t, 409, "release_state", "POST", "/v1/deployments/"+v2+"/rollout/abort", nil); !strings.Contains(pr.Detail, "done") {
		t.Errorf("abort after done: %q", pr.Detail)
	}
}

func TestReleaseCanaryAutoAborts(t *testing.T) {
	c := item(t, "release.canary-abort")
	// Analysis on a project with no traffic is inconclusive; with no patience
	// for it and abort as the answer, the release aborts by itself.
	p, web, v1 := releaseProject(t, c, map[string]any{"strategy": "canary",
		"steps": []map[string]any{{"weight": 25, "duration": 2}, {"weight": 100, "duration": 2}}, "analysis": []map[string]any{{"metric": "error_rate"}}},
		map[string]any{"release.analysis.inconclusive_limit": 0, "release.on_inconclusive": "abort"})
	v2 := newRelease(t, c, web)
	r := waitRollout(t, c, v2, "aborted", func(r rolloutView) bool { return r.State == "aborted" })
	if !strings.Contains(r.Reason, "inconclusive") {
		t.Errorf("reason %q: want the inconclusive analysis", r.Reason)
	}
	eventually(t, func() string { return "the canary was not removed, or the old version stopped" }, func() bool {
		ok := 0
		for _, d := range p.deployments(t, web) {
			if d.ID == v2 && d.State == "removed" || d.ID == v1 && d.State == "active" {
				ok++
			}
		}
		return ok == 2
	})
}

func TestReleaseIacRoundTrip(t *testing.T) {
	c := item(t, "release.iac-pull")
	p, _, _ := releaseProject(t, c, map[string]any{"strategy": "canary", "sticky": false,
		"steps":    []map[string]any{{"weight": 5, "duration": 600}, {"weight": 25, "approval": true}, {"weight": 100, "duration": 600}},
		"analysis": []map[string]any{{"metric": "latency", "percentile": 95, "threshold": 20}}}, nil)
	k := newOpsCLI(t, c)
	k.must(t, 0, "pull", "--project", p.ID, "-o", k.file())
	if f := k.read(t); !strings.Contains(f, "canary") || !strings.Contains(f, "approval") {
		t.Errorf("the pulled file lacks the release:\n%s", f)
	}
	if out := k.must(t, 0, "plan", "-f", k.file()); !strings.Contains(out, "No changes") {
		t.Errorf("plan right after pull on a project with a canary should report no changes:\n%s", out)
	}
	// A bad release is refused at stage, field by field.
	web := p.view(t).Resources[0].ID
	if pr := c.fails(t, 422, "", "POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": web,
		"patch": map[string]any{"config": map[string]any{"release": map[string]any{"strategy": "canary", "steps": []map[string]any{{"weight": 50, "duration": 0.2}}}}}}); !strings.Contains(pr.Detail, "config.release.steps.0.duration") {
		t.Errorf("a step shorter than the minimum: %q", pr.Detail)
	}
}
