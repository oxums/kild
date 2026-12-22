package api_test

import (
	"fmt"
	"strings"
	"testing"
)

// The automations section of the project file (D354): plan, apply, pull, and
// what may not happen by accident.
func TestAutomationsProjectFile(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("autofile")
	h.fakeAI(owner, p.Project.ID, true)
	base := "/v1/projects/" + p.Project.ID

	type plan struct {
		Hash        string
		Changes     bool
		Destructive bool
		Automations []struct {
			Key, Change string
			Fields      []struct{ Path string }
		}
	}
	planned := func(content string) plan {
		t.Helper()
		var out plan
		owner.ok("POST", base+"/iac/plan", map[string]any{"content": content}, &out)
		return out
	}
	apply := func(content string, more map[string]any) {
		t.Helper()
		body := map[string]any{"content": content, "hash": planned(content).Hash}
		for k, v := range more {
			body[k] = v
		}
		var out struct{ Failed []string }
		owner.ok("POST", base+"/iac/apply", body, &out)
		if len(out.Failed) > 0 {
			t.Fatalf("not applied: %v", out.Failed)
		}
	}
	list := func() []automationView {
		t.Helper()
		var out struct{ Items []automationView }
		owner.ok("GET", base+"/automations", nil, &out)
		return out.Items
	}
	pulled := func() string {
		t.Helper()
		var out struct{ Content string }
		owner.ok("GET", base+"/iac/pull", nil, &out)
		return out.Content
	}

	without := pulled()
	if strings.Contains(without, "automations:") {
		t.Fatalf("an empty section:\n%s", without)
	}
	file := without + `automations:
  Fix it:
    environment: production
    enabled: true
    triggers:
      - { type: event, events: [deployment.failed], environments: [production] }
      - { type: incoming }
    prompt: |
      Find out why it failed.
      Open a fix.
    workspace: { repository: acme/docs }
    budgetUsd: 5
`
	if pl := planned(file); !pl.Changes || len(pl.Automations) != 1 || pl.Automations[0].Change != "added" || len(list()) != 0 {
		t.Fatalf("plan %+v", pl)
	}
	apply(file, nil)
	got := list()
	if len(got) != 1 || !got[0].Enabled || got[0].RunAs == "" || len(got[0].Triggers) != 2 {
		t.Fatalf("applied %+v", got)
	}
	if pl := planned(file); pl.Changes {
		t.Errorf("planned again it changes: %+v", pl)
	}
	out := pulled()
	if pl := planned(out); pl.Changes || strings.Contains(out, "whsec_") {
		t.Errorf("pulled, it changes %+v:\n%s", pl, out)
	}

	// A change keeps the incoming address and its secret.
	changed := strings.Replace(file, "Open a fix.", "Open the smallest fix.", 1)
	if pl := planned(changed); len(pl.Automations) != 1 || len(pl.Automations[0].Fields) != 1 || pl.Automations[0].Fields[0].Path != "/prompt" {
		t.Errorf("plan of a new prompt: %+v", pl)
	}
	apply(changed, nil)
	if now := list(); now[0].ID != got[0].ID || now[0].Triggers[1].ID != got[0].Triggers[1].ID {
		t.Errorf("after a change: %+v, before: %+v", now, got)
	}

	// Mistakes are found by the plan, with their line.
	for bad, want := range map[string]string{
		strings.Replace(file, "deployment.failed", "deployment.exploded", 1): "not an event",
		strings.Replace(file, "environment: ", "environment: no-", 1):        "no environment",
		strings.Replace(file, "budgetUsd: 5", "budgetUsd: 0", 1):             "monthly budget",
	} {
		var pb map[string]any
		owner.do("POST", base+"/iac/plan", map[string]any{"content": bad}, &pb)
		if got := fmt.Sprint(pb); pb["code"] != "iac_invalid" || !strings.Contains(got, want) || !strings.Contains(got, "line ") {
			t.Errorf("want %q with its line, got %s", want, got)
		}
	}

	// Without the section nothing is touched; with one that lists none, all go, after a confirmation.
	if pl := planned(without); pl.Changes {
		t.Errorf("a file without the section: %+v", pl)
	}
	none := without + "automations: {}\n"
	pl := planned(none)
	if !pl.Destructive {
		t.Errorf("a removal is not destructive: %+v", pl)
	}
	if pb := owner.fails(428, "confirmation_required", "POST", base+"/iac/apply", map[string]any{"content": none, "hash": pl.Hash}); !strings.Contains(pb.Detail, "automation Fix it") || len(list()) != 1 {
		t.Errorf("without a confirmation: %+v", pb)
	}
	apply(none, map[string]any{"confirmDestructive": true})
	if left := list(); len(left) != 0 {
		t.Errorf("left: %+v", left)
	}
}
