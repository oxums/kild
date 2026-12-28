package api

// The automations section of the project file (D354, docs/24-iac-file.md).
// Automations are records of the project, not part of an environment's
// document, so they are applied after the environments, one by one.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/automations"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac"
	"github.com/lu2000luk/kild/core/store"
)

// iacAutomations is what a file changes in a project's automations.
type iacAutomations struct {
	changes []iac.ResourceChange
	want    map[string]iac.AutomationSpec
	live    map[string]*automations.Automation
}

// iacLive is a project's automations as stored and in file form, by name.
func (s *Server) iacLive(ctx context.Context, ops store.Ops, projectID string) (map[string]*automations.Automation, map[string]iac.AutomationSpec, map[string]string, error) {
	envs, err := ops.ListEnvironments(ctx, projectID)
	if err != nil {
		return nil, nil, nil, err
	}
	ids, names := map[string]string{}, map[string]string{}
	for _, e := range envs {
		ids[e.Name], names[e.ID] = e.ID, e.Name
	}
	name := func(id string) string {
		if n, ok := names[id]; ok {
			return n
		}
		return id // the environment is gone
	}
	list, err := s.automations.List(ctx, projectID)
	if err != nil {
		return nil, nil, nil, err
	}
	live, specs := map[string]*automations.Automation{}, map[string]iac.AutomationSpec{}
	for _, a := range list {
		spec := iac.AutomationSpec{Environment: name(a.EnvironmentID), Enabled: &a.Enabled, Prompt: a.Prompt, BudgetUSD: &a.BudgetUSD, Workspace: iac.AutomationCheckout(a.Workspace)}
		for _, t := range a.Triggers {
			st := iac.AutomationStart{Type: t.Type, Events: t.Events, Schedule: t.Schedule, Timezone: t.Timezone}
			for _, id := range t.Environments {
				st.Environments = append(st.Environments, name(id))
			}
			spec.Triggers = append(spec.Triggers, st)
		}
		live[a.Name], specs[a.Name] = a, spec
	}
	return live, specs, ids, nil
}

// iacLiveAutomations is what kild pull writes; nil when there are none.
func (s *Server) iacLiveAutomations(ctx context.Context, ops store.Ops, projectID string) (map[string]iac.AutomationSpec, error) {
	_, specs, _, err := s.iacLive(ctx, ops, projectID)
	if len(specs) == 0 {
		return nil, err
	}
	return specs, err
}

// iacAutomations plans the file's automations section and checks what it
// changes as the operation itself would. A file without the section, and a plan
// of some of the file's environments, leave them alone. Who may only read gets
// the plan without the checks that need the right to change them.
func (s *Server) iacAutomations(ctx context.Context, p *auth.Principal, projectID string, in *IaCFileInput, change bool) (*iacAutomations, error) {
	out := &iacAutomations{}
	if len(in.Content) > iac.SetMaxBytes.Get(s.cfg, config.Instance) {
		return out, nil // iacPrepare refuses it
	}
	parsed, err := iac.Parse([]byte(in.Content))
	if err != nil {
		return nil, err
	}
	some := splitList(in.Environments)
	if parsed.File.Automations == nil || len(some) > 0 && slices.ContainsFunc(parsed.Environments(), func(n string) bool { return !slices.Contains(some, n) }) {
		return out, nil
	}
	if _, err := s.Authz.Project(ctx, p, authz.Read, projectID); err != nil {
		return nil, err
	}
	live, specs, ids, err := s.iacLive(ctx, s.st, projectID)
	if err != nil {
		return nil, err
	}
	out.want, out.live, out.changes = parsed.File.Automations, live, iac.PlanAutomations(specs, parsed.File.Automations)
	if change && len(out.changes) > 0 {
		if _, err := s.Authz.Project(ctx, p, authz.Edit, projectID); err != nil {
			return nil, err
		}
		if err := s.Auth.Lasting(p); err != nil { // as create-automation (lasting.go)
			return nil, err
		}
	}
	known := maps.Clone(ids)
	if len(ids) > 0 {
		other := ids[slices.Min(slices.Collect(maps.Keys(ids)))]
		for _, n := range parsed.Environments() { // one this apply creates: the rest of the automation is checked against another of the project's
			if known[n] == "" {
				known[n] = other
			}
		}
	}
	var problems []iac.Problem
	for _, c := range out.changes {
		if c.Change == domain.ResourceRemoved {
			if a := live[c.Key]; change {
				if _, _, err := s.Authz.Env(ctx, p, authz.Edit, a.EnvironmentID); err != nil && !errors.Is(err, store.ErrNotFound) {
					return nil, err
				}
			}
			continue
		}
		at := iac.Problem{Path: "/automations/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(c.Key)}
		body, missing := iacAutomationInput(c.Key, out.want[c.Key], live[c.Key], known)
		if missing != "" {
			if slices.Contains(parsed.Environments(), missing) {
				continue // the project's first environment: the automation is checked once it exists
			}
			at.Message, at.Fix = fmt.Sprintf("This project has no environment %q.", missing), "Name one it has, or add it under environments: to create it."
			problems = append(problems, at)
			continue
		}
		old := ""
		if a := live[c.Key]; a != nil {
			old = a.ID
		}
		err := s.automations.Check(ctx, p, projectID, old, body)
		switch {
		case err == nil, !change && errors.Is(err, authz.ErrForbidden):
		case errors.Is(err, store.ErrInvalid):
			at.Message = automations.Sentence(err)
			problems = append(problems, at)
		default:
			return nil, err
		}
	}
	if len(problems) > 0 {
		return nil, parsed.Locate("", problems)
	}
	return out, nil
}

// iacAutomationInput is spec as the operation takes it. Triggers that stay the
// same keep their id, and with it an incoming address its secret. missing is an
// environment that does not exist.
func iacAutomationInput(name string, spec iac.AutomationSpec, old *automations.Automation, ids map[string]string) (in automations.AutomationInput, missing string) {
	id := func(n string) string {
		v, ok := ids[n]
		if !ok && missing == "" {
			missing = n
		}
		return v
	}
	env, ws := id(spec.Environment), automations.AutomationWorkspace(spec.Workspace)
	in = automations.AutomationInput{Name: &name, EnvironmentID: &env, Prompt: &spec.Prompt, Workspace: &ws, BudgetUSD: spec.BudgetUSD}
	if spec.Enabled != nil && (old == nil || old.Enabled != *spec.Enabled) {
		in.Enabled = spec.Enabled
	}
	var free []automations.AutomationTrigger
	if old != nil {
		free = slices.Clone(old.Triggers)
	}
	list := []automations.AutomationTrigger{}
	for _, st := range spec.Triggers {
		t := automations.AutomationTrigger{Type: st.Type, Events: st.Events, Schedule: st.Schedule, Timezone: st.Timezone}
		for _, n := range st.Environments {
			t.Environments = append(t.Environments, id(n))
		}
		if i := slices.IndexFunc(free, func(o automations.AutomationTrigger) bool {
			o.ID, o.Path = "", ""
			return reflect.DeepEqual(o, t)
		}); i >= 0 {
			t.ID = free[i].ID
			free = slices.Delete(free, i, i+1)
		}
		list = append(list, t)
	}
	in.Triggers = &list
	return in, missing
}

// iacApplyAutomations makes the planned changes and returns what failed.
func (s *Server) iacApplyAutomations(ctx context.Context, p *auth.Principal, projectID string, autos *iacAutomations) (failed []string) {
	if len(autos.changes) == 0 {
		return nil
	}
	ids := map[string]string{} // again: the apply may have created some
	envs, err := s.st.ListEnvironments(ctx, projectID)
	for _, e := range envs {
		ids[e.Name] = e.ID
	}
	for _, c := range autos.changes {
		cerr := err
		if old := autos.live[c.Key]; cerr != nil {
		} else if c.Change == domain.ResourceRemoved {
			if cerr = s.automations.Delete(ctx, old.ID); cerr == nil {
				s.auditAccess(ctx, "automation.delete", old.ID, old.Name, projectID, map[string]any{"kind": "automation", "file": true})
			}
		} else {
			in, missing := iacAutomationInput(c.Key, autos.want[c.Key], old, ids)
			var a *automations.Automation
			action := "automation.update"
			switch {
			case missing != "":
				cerr = fmt.Errorf("%w: this project has no environment %q", store.ErrInvalid, missing)
			case old == nil:
				action = "automation.create"
				a, _, cerr = s.automations.Create(ctx, p, projectID, in)
			default:
				a, _, cerr = s.automations.Update(ctx, p, old.ID, in, func(v int) error {
					if v != old.Version {
						return fmt.Errorf("%w: someone changed it during the apply", store.ErrConflict)
					}
					return nil
				})
			}
			if cerr == nil {
				s.auditAccess(ctx, action, a.ID, a.Name, projectID, map[string]any{"kind": "automation", "repository": a.Workspace.Repository, "enabled": a.Enabled, "file": true})
			}
		}
		if cerr != nil {
			failed = append(failed, c.Key+": "+automations.Sentence(cerr))
		}
	}
	return failed
}
