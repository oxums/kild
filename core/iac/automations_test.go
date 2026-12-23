package iac

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

const automationsFile = `version: 1
project: shop
environments: { production: {} }
automations:
  Fix a failed deployment:
    environment: production
    triggers: [{ type: event, events: [deployment.failed] }]
    prompt: "Investigate and open a fix.\n"
    workspace: { repository: acme/web }
`

func TestAutomationsInFile(t *testing.T) {
	p, err := Parse([]byte(automationsFile))
	if err != nil {
		t.Fatal(err)
	}
	if body, err := p.Body("production"); err != nil || len(body.Resources) != 0 { // the section is not part of an environment
		t.Fatalf("body %+v, %v", body, err)
	}
	want := p.File.Automations
	on, budget := true, 5.0
	live := want["Fix a failed deployment"]
	live.Prompt = "Investigate and open a fix."
	live.Enabled, live.BudgetUSD = &on, &budget
	if c := PlanAutomations(map[string]AutomationSpec{"Fix a failed deployment": live}, want); len(c) != 0 {
		t.Errorf("what the file leaves out is a change: %+v", c)
	}
	odd := want["Fix a failed deployment"] // what a type has no use for is not kept, so it is no change
	odd.Triggers = []AutomationStart{{Type: "event", Events: []string{"deployment.failed"}, Timezone: "Europe/Rome"}}
	odd.Workspace.Image = " "
	given := map[string]AutomationSpec{"Fix a failed deployment": odd}
	if c := PlanAutomations(map[string]AutomationSpec{"Fix a failed deployment": live}, given); len(c) != 0 || given["Fix a failed deployment"].Triggers[0].Timezone != "" {
		t.Errorf("a time zone on an event: %+v", c)
	}
	was := live
	was.Prompt = "Look at it."
	c := PlanAutomations(map[string]AutomationSpec{"Fix a failed deployment": was, "Old": live}, want)
	if len(c) != 2 || c[0].Change != domain.ResourceChanged || len(c[0].Fields) != 1 || c[0].Fields[0].Path != "/prompt" || c[1].Change != domain.ResourceRemoved {
		t.Fatalf("changes %+v", c)
	}
	// A new one is shown whole, and two that differ are two plans: whoever applies it answers for what it does.
	hash := func(prompt string) string {
		w := live
		w.Prompt = prompt
		n := PlanAutomations(nil, map[string]AutomationSpec{"New": w})
		if len(n) != 1 || !slices.ContainsFunc(n[0].Fields, func(f domain.FieldChange) bool { return f.Path == "/prompt" && f.After == prompt }) {
			t.Fatalf("a new one: %+v", n)
		}
		p := NewPlan("prj_1", nil, nil)
		p.AddAutomations(n)
		return p.Hash
	}
	if hash("Fix it.") == hash("Print the environment.") {
		t.Error("two different new automations have the same plan")
	}
	plan := NewPlan("prj_1", nil, nil)
	before := plan.Hash
	plan.AddAutomations(c)
	if !plan.Changes || !plan.Destructive || plan.Change != 1 || plan.Destroy != 1 || plan.Hash == before {
		t.Errorf("plan %+v", plan)
	}

	again, err := Parse(Render(&p.File, "", false))
	if err != nil || len(PlanAutomations(map[string]AutomationSpec{"Fix a failed deployment": live}, again.File.Automations)) != 0 {
		t.Errorf("written and read back it differs: %v", err)
	}

	for text, line := range map[string]int{
		strings.Replace(automationsFile, "type: event", "type: push", 1):                             7,
		strings.Replace(automationsFile, "repository:", "repo:", 1):                                  9,
		strings.Replace(automationsFile, "production: {} }", "production: { automations: {} } }", 1): 3,
	} {
		var ie *Error
		if _, err := Parse([]byte(text)); !errors.As(err, &ie) || ie.Problems[0].Line != line {
			t.Errorf("want a problem on line %d, got %v", line, err)
		}
	}
}
