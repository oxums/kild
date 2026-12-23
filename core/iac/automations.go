package iac

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
)

// AutomationSpec is one automation of the project (D354). It belongs to the
// project, not to an environment, so overrides do not reach it.
type AutomationSpec struct {
	Environment string             `json:"environment" doc:"Where its coding tasks and their sandboxes live, by name."`
	Enabled     *bool              `json:"enabled,omitempty" doc:"Left out: plan and apply leave it as it is, and a new automation is off. Applying true makes it run as you."`
	Triggers    []AutomationStart  `json:"triggers" doc:"What starts it: any of them does."`
	Prompt      string             `json:"prompt" doc:"What to do. The event comes along on its own, as data."`
	Workspace   AutomationCheckout `json:"workspace"`
	BudgetUSD   *float64           `json:"budgetUsd,omitempty" doc:"US dollars per calendar month (UTC). Left out: as it is; a new automation gets automations.budget.default_usd."`
}

// AutomationStart is one thing that starts an automation.
type AutomationStart struct {
	Type         string   `json:"type" enum:"event,schedule,incoming" doc:"incoming: a signed address. Its secret is never in the file: kild automations secret shows it."`
	Events       []string `json:"events,omitempty" doc:"event: types (deployment.failed) or groups (deployment.*). kild automations events lists them."`
	Environments []string `json:"environments,omitempty" doc:"event: only in these environments, by name."`
	Schedule     string   `json:"schedule,omitempty" doc:"schedule: five cron fields, or @daily, @weekly…"`
	Timezone     string   `json:"timezone,omitempty" doc:"schedule: an IANA name. Default: UTC."`
}

// AutomationCheckout is where the agent works.
type AutomationCheckout struct {
	Repository string `json:"repository" doc:"owner/name"`
	BaseBranch string `json:"baseBranch,omitempty"`
	Source     string `json:"source,omitempty" doc:"The source provider instance (g/*)."`
	Image      string `json:"image,omitempty"`
	Setup      string `json:"setup,omitempty"`
}

// normal is a as Kild stores it: a YAML block's last newline and what a trigger's type has no use for are no change.
func (a AutomationSpec) normal() AutomationSpec {
	w := &a.Workspace
	for _, v := range []*string{&a.Prompt, &w.Repository, &w.BaseBranch, &w.Source, &w.Image, &w.Setup} {
		*v = strings.TrimSpace(*v)
	}
	a.Triggers = slices.Clone(a.Triggers)
	for i, t := range a.Triggers {
		if t.Type != "event" {
			t.Events, t.Environments = nil, nil
		}
		if t.Type != "schedule" {
			t.Schedule, t.Timezone = "", ""
		}
		a.Triggers[i] = t
	}
	return a
}

// PlanAutomations compares the project's automations with the file's, by name.
// What the file leaves out (enabled, budgetUsd) is not a change. want is left as Kild stores it.
func PlanAutomations(live, want map[string]AutomationSpec) []ResourceChange {
	keys := map[string]bool{}
	for k := range live {
		keys[k] = true
	}
	for k := range want {
		keys[k] = true
	}
	var out []ResourceChange
	for _, name := range sortedKeys(keys) {
		was, isLive := live[name]
		w, wanted := want[name]
		if wanted {
			w = w.normal()
			want[name] = w // what is applied is what was compared
		}
		c := ResourceChange{Key: name, Kind: "automation", Name: name}
		switch {
		case !isLive:
			c.Change = domain.ResourceAdded
			diffValues(nil, map[string]any{}, jsonValue(w), &c.Fields) // all of it: it runs with the rights of whoever applies it
		case !wanted:
			c.Change = domain.ResourceRemoved
		default:
			if w.Enabled == nil {
				w.Enabled = was.Enabled
			}
			if w.BudgetUSD == nil {
				w.BudgetUSD = was.BudgetUSD
			}
			if diffValues(nil, jsonValue(was), jsonValue(w), &c.Fields); len(c.Fields) == 0 {
				continue
			}
			c.Change = domain.ResourceChanged
		}
		out = append(out, c)
	}
	return out
}

// AddAutomations puts the automations' changes in the plan, its totals and its hash.
func (p *Plan) AddAutomations(changes []ResourceChange) {
	if len(changes) == 0 {
		return
	}
	p.Automations, p.Changes = changes, true
	for _, c := range changes {
		switch c.Change {
		case domain.ResourceAdded:
			p.Add++
		case domain.ResourceRemoved:
			p.Destroy++
			p.Destructive = true
		default:
			p.Change++
		}
	}
	raw, _ := json.Marshal(changes)
	sum := sha256.Sum256(append([]byte(p.Hash), raw...))
	p.Hash = "plan_" + hex.EncodeToString(sum[:12])
}
