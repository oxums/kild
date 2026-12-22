package parity

import (
	"strings"
	"testing"
	"time"
)

// P4 automations (docs/33, D354) through the public API: a deployment that
// fails starts an agent, which opens one pull request; when that pull
// request's own preview fails too, the automation stays quiet. ai/fake
// plays the agent, g/fake the forge.

type automationState struct {
	ID       string
	Enabled  bool
	Month    struct{ CostMicros uint64 }
	Skipped  struct{ Own, Busy, Hourly int }
	Recent   []struct{ ID, State string }
	Triggers []struct{ ID string }
}

type automationRunState struct {
	ID, State, Message, TaskID string
	Cause                      struct{ Type, Event string }
	PullRequest                *struct {
		Number int
		Commit string
	}
}

func TestAutomationsFailedDeployment(t *testing.T) {
	c := item(t, "automations.pull-request")
	p, _ := previewProject(t, c, "api")

	// A model without a price cannot be held to a budget, so ai/fake gets one.
	var list []struct{ ID, Kind string }
	c.ok(t, "GET", "/v1/components", nil, &list)
	for _, in := range list {
		if in.Kind == "ai" {
			c.ok(t, "PUT", "/v1/ai/providers/"+in.ID+"/budget", map[string]any{"limit": map[string]any{"tokens": 0, "usdMicros": 0},
				"prices": map[string]any{"fake-1": map[string]any{"input": 1_000_000, "output": 1_000_000, "cacheWrite": 0, "cacheRead": 0}}}, nil)
			t.Cleanup(func() {
				_ = c.call("PUT", "/v1/ai/providers/"+in.ID+"/budget", map[string]any{"limit": map[string]any{"tokens": 0, "usdMicros": 0}, "prices": map[string]any{}}, nil)
			})
		}
	}
	input := map[string]any{"name": "Fix a failed deployment", "environmentId": p.Env, "enabled": true, "budgetUsd": 5,
		"prompt": "Add a health endpoint that answers ok.", "workspace": map[string]any{"repository": "acme/api"},
		"triggers": []any{map[string]any{"type": "event", "events": []string{"deployment.failed", "deployment.crashed"}}}}
	if pb := c.fails(t, 422, "", "POST", "/v1/projects/"+p.ID+"/automations", input); !strings.Contains(pb.Detail, "automations.enabled") {
		t.Errorf("off by default, but the answer is %q", pb.Detail)
	}
	c.ok(t, "PUT", "/v1/config/project/automations.enabled?id="+p.ID, map[string]any{"value": true}, nil)
	var saved struct{ Automation automationState }
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/automations", input, &saved)
	id := saved.Automation.ID
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/automations/"+id+"?confirm=Fix%20a%20failed%20deployment", nil, nil) })

	// A deployment fails: one run, one pull request.
	web := byName(p.view(t))["Web"].ID
	p.update(t, web, map[string]any{"config": map[string]any{"simulateBuildFailure": true}})
	p.apply(t, true, "this one fails")
	var runs struct{ Items []automationRunState }
	eventually(t, func() string { return "the automation opened no pull request: " + toJSON(runs) }, func() bool {
		c.ok(t, "GET", "/v1/automations/"+id+"/runs", nil, &runs)
		return len(runs.Items) > 0 && runs.Items[0].State != "running" && runs.Items[0].State != "waiting"
	})
	run := runs.Items[len(runs.Items)-1]
	if run.State != "done" || run.PullRequest == nil || run.Cause.Type != "event" || !strings.HasPrefix(run.Cause.Event, "deployment.") {
		t.Fatalf("the run: %+v", run)
	}
	var task struct {
		Task struct {
			Branch     string
			Automation *struct{ RunID string }
		}
	}
	c.ok(t, "GET", "/v1/coding-tasks/"+run.TaskID, nil, &task)
	if task.Task.Automation == nil || task.Task.Automation.RunID != run.ID {
		t.Fatalf("the task does not name its run: %+v", task)
	}
	before := len(runs.Items)

	// Its pull request gets a preview, whose copy of Web fails the same way: that starts nothing.
	hook := prHook(run.PullRequest.Number, "opened", run.PullRequest.Commit, false, "api")
	hook["ref"] = task.Task.Branch
	envsHook(t, c, "pull_request", hook)
	waitPreviews(t, c, p.ID, "a preview for the automation's pull request", func(l []previewItem) bool { return len(l) == 1 })
	var a automationState
	eventually(t, func() string { return "the failure of its own preview was not seen: " + toJSON(a) }, func() bool {
		c.ok(t, "GET", "/v1/automations/"+id, nil, &a)
		return a.Skipped.Own > 0
	})
	// And a fork's preview neither, though nothing names a run there.
	n := 5000 + int(seq.Add(1))
	envsHook(t, c, "pull_request", prHook(n, "opened", sha('f', int64(n), '4'), true, "api"))
	time.Sleep(500 * time.Millisecond) // long enough for a run to show if one started
	c.ok(t, "GET", "/v1/automations/"+id+"/runs", nil, &runs)
	if len(runs.Items) != before {
		t.Fatalf("%d runs, want %d: it set itself off: %+v", len(runs.Items), before, runs.Items)
	}
	if a.Month.CostMicros == 0 {
		t.Error("the month's cost is not counted")
	}
}
