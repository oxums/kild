package api

// Functions in a project file and in Terraform: what the editor's save does with a function (check the code on its
// runner and, for f/source and f/oci, work out how its container is built) is done for them too, before anything is
// written. The runner is asked outside the transaction, which holds up every other write.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/iac"
	"github.com/lu2000luk/kild/core/store"
)

// iacFunction is one function as its runner prepared it; r is nil when this server has no runner.
type iacFunction struct {
	code string // what it was made from (iac.FunctionCode)
	r    *domain.Resource
}

// iacPrepared is what the runners said, by environment name and key.
type iacPrepared map[string]iacFunction

// iacNeedsRunner reports whether change rc made something of r that its runner has to look at.
func iacNeedsRunner(rc iac.ResourceChange, r *domain.Resource) bool {
	if rc.Change == domain.ResourceRemoved || !iac.RunnerBuilt(r) || !iac.HasCode(r) {
		return false
	}
	if rc.Change == domain.ResourceAdded || functions.Of(r).Tier == "" {
		return true
	}
	for _, f := range rc.Fields {
		if f.Path == "/spec" || strings.HasPrefix(f.Path, "/spec/function") || strings.HasPrefix(f.Path, "/bindings") {
			return true
		}
	}
	return false
}

// each calls f with every function of ep that needs its runner.
func (iacPrepared) each(ep *iac.EnvPlan, f func(key, id string, r *domain.Resource) error) error {
	for _, rc := range ep.Resources {
		id := iac.KeyID(ep.Document, rc.Key)
		if r := ep.Document.Resources[id]; r != nil && iacNeedsRunner(rc, r) {
			if err := f(rc.Key, id, r); err != nil {
				return err
			}
		}
	}
	return nil
}

// apply puts what the runners wrote into ep's document. False: a function is not the one they saw.
func (m iacPrepared) apply(ep *iac.EnvPlan) bool {
	return m.each(ep, func(key, _ string, r *domain.Resource) error {
		got, ok := m[ep.Name+"/"+key]
		if !ok || got.code != iac.FunctionCode(r) {
			return store.ErrConflict
		}
		if got.r != nil {
			iac.TakePlan(r, got.r)
		}
		return nil
	}) == nil
}

// prepare asks the runners about every function ep changes.
func (m iacPrepared) prepare(ctx context.Context, s *Server, e *domain.Environment, ep *iac.EnvPlan) (warnings []string, problems []iac.Problem, err error) {
	err = m.each(ep, func(key, id string, r *domain.Resource) error {
		at := "/resources/" + key + "/spec/function"
		warn := func(msg string) { warnings = append(warnings, ep.Name+": "+key+": "+msg) }
		var raw struct{ Function json.RawMessage }
		_ = json.Unmarshal(r.Spec, &raw) // it has code, so it is an object
		dec := json.NewDecoder(bytes.NewReader(raw.Function))
		dec.DisallowUnknownFields()
		var sp functions.Spec
		if err := dec.Decode(&sp); err != nil {
			if f, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
				warn(fmt.Sprintf("a function has no setting %s, so it does nothing. Take it out, or fix its name.", f))
			} else {
				problems = append(problems, iac.Problem{Path: at, Message: "This is not a function: " + strings.TrimPrefix(err.Error(), "json: ") + ".", Fix: "Compare it with a function from kild pull."})
				return nil
			}
		}
		nr, chk, err := s.prepareFunction(ctx, e, &domain.Revision{Document: ep.Document}, id, r, *functions.Of(r), "")
		for _, w := range chk.Warnings {
			warn(w)
		}
		var pb *Problem
		switch {
		case errors.Is(err, functions.ErrNoRunner): // written as it is, so a file can be applied before the runner is there
			warn("this server has no function runner, so the function is saved and cannot run yet. Add a runner in Settings › Components, then apply a change to the function or save it in its Code tab.")
			m[ep.Name+"/"+key] = iacFunction{code: iac.FunctionCode(r)}
			return nil
		case errors.As(err, &pb):
			problems = append(problems, iac.Problem{Path: at, Message: pb.Title + ": " + pb.Detail})
			return nil
		case errors.Is(err, store.ErrInvalid):
			problems = append(problems, iac.Problem{Path: at, Message: strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": ")})
			return nil
		case err != nil:
			return err
		}
		for _, msg := range chk.Errors {
			problems = append(problems, iac.Problem{Path: at, Message: msg})
		}
		m[ep.Name+"/"+key] = iacFunction{code: iac.FunctionCode(r), r: nr}
		return nil
	})
	return warnings, problems, err
}

// iacFunctions asks the runners about every function plan changes, and adds what they warn about to it.
func (s *Server) iacFunctions(ctx context.Context, run *iacRun, plan *iac.Plan) (iacPrepared, error) {
	m := iacPrepared{}
	var problems []iac.Problem
	for i := range plan.Environments {
		ep := &plan.Environments[i]
		e := run.envs[ep.Name]
		if e == nil { // made by the apply
			e = &domain.Environment{ProjectID: run.project.ID, Name: ep.Name}
		}
		warnings, ps, err := m.prepare(ctx, s, e, ep)
		if err != nil {
			return nil, err
		}
		plan.Warnings = append(plan.Warnings, warnings...)
		var ie *iac.Error
		if len(ps) > 0 && errors.As(run.parsed.Locate(ep.Name, ps), &ie) {
			problems = append(problems, ie.Problems...)
		}
	}
	if len(problems) > 0 {
		return nil, &iac.Error{Problems: problems}
	}
	return m, nil
}

// iacPlanFunctions is iacFunctions for an apply. A plan that is not the one the caller saw is not asked about:
// the apply refuses it.
func (s *Server) iacPlanFunctions(ctx context.Context, p *auth.Principal, projectID string, in *IaCApplyInput, autos *iacAutomations) (iacPrepared, error) {
	var run *iacRun
	var plan *iac.Plan
	err := s.st.Read(ctx, func(ops store.Ops) (err error) {
		if run, err = s.iacPrepare(ctx, ops, p, projectID, &in.IaCFileInput, authz.Edit); err != nil {
			return err
		}
		plan, err = s.iacPlan(ctx, ops, run, &in.IaCFileInput, true)
		return err
	})
	if err != nil {
		return nil, err
	}
	if plan.AddAutomations(autos.changes); plan.Hash != in.Hash {
		return nil, nil
	}
	return s.iacFunctions(ctx, run, plan)
}
