package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/envs"
	"github.com/oxums/kild/core/iac"
	"github.com/oxums/kild/core/secrets"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/vars"
)

// IaCFileInput is the project file and what a plan needs besides it.
type IaCFileInput struct {
	Content      string            `json:"content" doc:"The project file (.kild/project.yaml), YAML or JSON. At most iac.file.max_bytes."`
	Filename     string            `json:"filename,omitempty" doc:"Its path, for messages only."`
	Environments []string          `json:"environments,omitempty" doc:"Only these of the file's environments, by name. Default: every environment the file lists."`
	Env          map[string]string `json:"env,omitempty" doc:"Values of the local environment variables the file names with fromEnv (secrets). Sealed on the server, never stored in plain text and never returned."`
}

// IaCApplyInput is a plan to apply.
type IaCApplyInput struct {
	IaCFileInput
	Hash               string           `json:"hash" minLength:"1" doc:"The hash of the plan you reviewed. Apply plans again and refuses (409 plan_stale) when the result differs."`
	BaseRevisions      map[string]int64 `json:"baseRevisions,omitempty" doc:"The plan's base revision per environment, to name what moved in a 409."`
	ConfirmDestructive bool             `json:"confirmDestructive,omitempty" doc:"Required when the plan removes resources."`
	CreateEnvironments bool             `json:"createEnvironments,omitempty" doc:"Create the file's environments that do not exist yet."`
	Message            string           `json:"message,omitempty" maxLength:"2000" doc:"Revision message. Default: \"kild apply\"."`
	Deploy             bool             `json:"deploy,omitempty" doc:"Deploy what changed (and stop what was removed), like applying staged changes with deploy. Needs the deploy permission."`
}

// IaCApplyResult is what an apply wrote.
type IaCApplyResult struct {
	Plan        *iac.Plan        `json:"plan"`
	Revisions   map[string]int64 `json:"revisions" doc:"The new head revision of each environment that changed, by name."`
	Created     []string         `json:"created,omitempty" doc:"Environments created."`
	Deployments []DeploymentView `json:"deployments"`
	Failed      []string         `json:"failed,omitempty" doc:"Automations that could not be changed, and why. They come after the environments, which are applied."`
}

// IaCPullResult is the live project as a file.
type IaCPullResult struct {
	Content      string    `json:"content" doc:"The file, ready to save as .kild/project.yaml (or kild.tf)."`
	File         *iac.File `json:"file" doc:"The same file as JSON."`
	Environments []string  `json:"environments"`
	Base         string    `json:"base" doc:"The environment written as the base; the others are overrides of it."`
	SchemaURL    string    `json:"schemaUrl"`
}

func (s *Server) registerIaC() {
	type schemaOut struct {
		ContentType  string `header:"Content-Type"`
		CacheControl string `header:"Cache-Control"`
		Body         []byte
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-project-file-schema", Method: http.MethodGet, Path: iac.SchemaPath, Tags: []string{"Infrastructure as code"},
		Summary: "JSON Schema of the project file", Description: "The schema of `.kild/project.yaml` (JSON Schema 2020-12), for editors: `kild pull` writes a `# yaml-language-server: $schema=…` comment pointing here. No sign-in needed."},
		func(context.Context, *empty) (*schemaOut, error) {
			return &schemaOut{ContentType: "application/schema+json", CacheControl: "public, max-age=300", Body: iac.Schema()}, nil
		})

	type planIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body IaCFileInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "iac-plan", Method: http.MethodPost, Path: "/v1/projects/{id}/iac/plan", Tags: []string{"Infrastructure as code"},
		Summary: "Plan a project file", Description: "Read-only: what applying the file would add, change and remove in each of its environments, field by field, with the head revision each was planned against and a hash for apply. " +
			"Secrets are shown as «secret». Invalid files answer 422 with every problem and its line. warnings name what apply would refuse, such as a domain or a public port that another service has. Needs read access to the environments.", Errors: []int{413, 422}},
		func(ctx context.Context, in *planIn) (*struct{ Body *iac.Plan }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			var plan *iac.Plan
			var run *iacRun
			err = s.st.Read(ctx, func(ops store.Ops) (err error) {
				if run, err = s.iacPrepare(ctx, ops, p, in.ID, &in.Body, authz.Read); err != nil {
					return err
				}
				if plan, err = s.iacPlan(ctx, ops, run, &in.Body, true); err != nil {
					return err
				}
				taken, err := s.iacTaken(ctx, ops, run, plan)
				plan.Warnings = append(plan.Warnings, taken...)
				return err
			})
			if err == nil {
				_, err = s.iacFunctions(ctx, run, plan)
			}
			if err == nil {
				var autos *iacAutomations
				if autos, err = s.iacAutomations(ctx, p, in.ID, &in.Body, false); err == nil {
					plan.AddAutomations(autos.changes)
				}
			}
			if err != nil {
				return nil, s.iacFail(err)
			}
			for i := range plan.Environments { // after the hash: what a registry says is not part of the plan
				ep := &plan.Environments[i]
				for _, w := range s.imageWarnings(ctx, s.imagePlatforms, in.ID, ep.EnvironmentID, ep.Document, func(_ string, r *domain.Resource) bool {
					return slices.ContainsFunc(ep.Resources, func(c iac.ResourceChange) bool {
						return c.Name == r.Name && c.Kind == r.Kind && c.Change != domain.ResourceRemoved
					})
				}) {
					ep.Warnings = append(ep.Warnings, w.Name+": "+w.Message)
				}
				ep.Warnings = append(ep.Warnings, s.loginWarnings(ctx, in.ID, ep.EnvironmentID, ep.Document, func(r *domain.Resource) bool {
					return slices.ContainsFunc(ep.Resources, func(c iac.ResourceChange) bool {
						return c.Name == r.Name && c.Kind == r.Kind && c.Change != domain.ResourceRemoved
					})
				})...)
			}
			return &struct{ Body *iac.Plan }{plan}, nil
		})

	type applyIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body IaCApplyInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "iac-apply", Method: http.MethodPost, Path: "/v1/projects/{id}/iac/apply", Tags: []string{"Infrastructure as code"},
		Summary: "Apply a project file", Description: "Plans again inside one transaction and refuses with 409 plan_stale when the result differs from the plan you reviewed (an environment moved, or the file changed). " +
			"Removing resources needs confirmDestructive (428 otherwise); missing environments are created only with createEnvironments. Each changed environment gets one new revision (compare-and-swap on its head); with deploy, what changed is deployed.",
		Errors: []int{409, 413, 422, 428}},
		func(ctx context.Context, in *applyIn) (*struct{ Body *IaCApplyResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			res, docs, err := s.iacApply(ctx, p, in.ID, &in.Body)
			if err != nil {
				return nil, s.iacFail(err)
			}
			for envID, doc := range docs {
				s.index.put(envID, doc)
			}
			return &struct{ Body *IaCApplyResult }{res}, nil
		})

	type pullIn struct {
		ID           string   `path:"id" doc:"Project id."`
		Environments []string `query:"environment" doc:"Environments to export, by name (repeat or comma-separate). Default: all you can read."`
		Format       string   `query:"format" enum:"yaml,json,terraform" default:"yaml" doc:"terraform: a configuration for the Terraform and OpenTofu provider, with import blocks."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "iac-pull", Method: http.MethodGet, Path: "/v1/projects/{id}/iac/pull", Tags: []string{"Infrastructure as code"},
		Summary: "Export a project as a file", Description: "The live environments as a project file: the base environment (iac.pull.base_environment) in full and the others as overrides, secrets as placeholders, in a stable form (pulling twice gives the same bytes; planning it right away shows no changes)."},
		func(ctx context.Context, in *pullIn) (*struct{ Body *IaCPullResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			var out *IaCPullResult
			err = s.st.Read(ctx, func(ops store.Ops) error {
				out, err = s.iacPull(ctx, ops, p, in.ID, splitList(in.Environments), in.Format)
				return err
			})
			if err != nil {
				return nil, s.iacFail(err)
			}
			return &struct{ Body *IaCPullResult }{out}, nil
		})
}

// iacRun is a parsed file with its project, the caller's roles and targets.
type iacRun struct {
	parsed  *iac.Parsed
	project *domain.Project
	roles   domain.Roles
	p       *auth.Principal
	envs    map[string]*domain.Environment // the project's environments the caller can read, by name
	first   string                         // the oldest of the project's environments, also when the caller cannot read it
	targets []string                       // the file's environments to plan, sorted
}

func (r *iacRun) can(act authz.Action, e *domain.Environment) bool {
	if e == nil {
		return authz.Decide(r.roles, r.p, act, authz.ProjectResource(r.project))
	}
	return authz.Decide(r.roles, r.p, act, authz.EnvResource(e, r.project))
}

// iacScope loads the project, the caller's roles (one query) and the
// environments the caller can read. A caller who can read nothing in the
// project gets 404, as elsewhere.
func (s *Server) iacScope(ctx context.Context, ops store.Ops, p *auth.Principal, projectID string) (*iacRun, error) {
	pr, err := ops.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	roles := domain.Roles{Instance: p.User.Role}
	if !p.IsAdmin() {
		if roles, err = ops.Roles(ctx, p.User.ID, pr.WorkspaceID, pr.ID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, fmt.Errorf("project %s: %w", projectID, store.ErrNotFound)
			}
			return nil, err
		}
	}
	run := &iacRun{project: pr, roles: roles, p: p, envs: map[string]*domain.Environment{}}
	envs, err := ops.ListEnvironments(ctx, pr.ID)
	if err != nil {
		return nil, err
	}
	for _, e := range envs {
		run.first = firstNonEmpty(run.first, e.Name)
		if run.can(authz.Read, e) {
			run.envs[e.Name] = e
		}
	}
	if len(run.envs) == 0 && !run.can(authz.Read, nil) {
		return nil, fmt.Errorf("project %s: %w", projectID, store.ErrNotFound)
	}
	return run, nil
}

// iacPrepare checks the size, parses the file, scopes the project and picks
// the target environments, checking act on each existing one.
func (s *Server) iacPrepare(ctx context.Context, ops store.Ops, p *auth.Principal, projectID string, in *IaCFileInput, act authz.Action) (*iacRun, error) {
	if max := iac.SetMaxBytes.Get(s.cfg, config.Instance); len(in.Content) > max {
		return nil, problem(http.StatusRequestEntityTooLarge, "too_large", "Project file too large",
			fmt.Sprintf("The file is %d bytes; the limit is %d (setting iac.file.max_bytes). Split it, or raise the limit: kild config set iac.file.max_bytes %d", len(in.Content), max, len(in.Content)))
	}
	parsed, err := iac.Parse([]byte(in.Content))
	if err != nil {
		return nil, err
	}
	run, err := s.iacScope(ctx, ops, p, projectID)
	if err != nil {
		return nil, err
	}
	run.parsed = parsed
	listed := parsed.Environments()
	if len(listed) == 0 {
		return nil, problem(http.StatusUnprocessableEntity, "iac_no_environments", "The file manages no environments",
			"A project file applies to the environments listed under `environments:`. Add the ones it manages, e.g.\nenvironments:\n  production: {}")
	}
	run.targets = listed
	if len(in.Environments) > 0 {
		run.targets = nil
		for _, n := range splitList(in.Environments) {
			if !slices.Contains(listed, n) {
				return nil, problem(http.StatusUnprocessableEntity, "iac_unknown_environment", "Environment not in the file",
					fmt.Sprintf("%q is not listed under environments: in the file (it lists %s). Add it there (`%s: {}` inherits the base), or pick one of those.", n, strings.Join(listed, ", "), n))
			}
			run.targets = append(run.targets, n)
		}
		slices.Sort(run.targets)
		run.targets = slices.Compact(run.targets)
	}
	for _, n := range run.targets {
		if e := run.envs[n]; e != nil && !run.can(act, e) {
			return nil, fmt.Errorf("%w: you may not %s environment %s", authz.ErrForbidden, act, n)
		}
	}
	return run, nil
}

// iacSecrets seals and opens one environment's values; dry seals nothing.
type iacSecrets struct {
	ctx              context.Context
	sealer           secrets.Sealer
	ks               secrets.KeyStore
	projectID, envID string
	dry              bool
	blind            bool // the caller may not edit: whether a sent value is the stored one is not theirs to learn
}

func (x iacSecrets) Seal(owner, name, plain string) (string, error) {
	if x.dry || x.envID == "" {
		return "«planned»", nil
	}
	return vars.Seal(x.ctx, x.sealer, x.ks, x.projectID, x.envID, owner, name, plain)
}

func (x iacSecrets) Open(owner, name, sealed string) (string, error) {
	if x.blind {
		return "", errors.New("not for this caller")
	}
	return vars.NewOpener(x.sealer, x.ks, x.envID)(x.ctx, owner, name, sealed)
}

// iacPlan plans every target against the heads read in ops (one query for
// all heads). dry seals nothing (plan); apply builds for real after creating
// missing environments, so new secrets are sealed for their environment.
func (s *Server) iacPlan(ctx context.Context, ops store.Ops, run *iacRun, in *IaCFileInput, dry bool) (*iac.Plan, error) {
	var ids []string
	for _, n := range run.targets {
		if e := run.envs[n]; e != nil {
			ids = append(ids, e.ID)
		}
	}
	heads, err := ops.HeadDocuments(ctx, ids)
	if err != nil {
		return nil, err
	}
	managed, err := iacManagedBy(ctx, ops, ids...)
	if err != nil {
		return nil, err
	}
	var plans []iac.EnvPlan
	var problems []iac.Problem
	var warnings []string
	for _, n := range run.targets {
		body, err := run.parsed.Body(n)
		if err != nil {
			return nil, err
		}
		e := run.envs[n]
		var live *domain.Document
		var envID string
		var base int64
		if e != nil {
			rev := heads[e.ID]
			if rev == nil {
				return nil, fmt.Errorf("environment %s has no head revision: %w", n, store.ErrNotFound)
			}
			live, envID, base = domain.WithoutHA(rev.Document), e.ID, rev.Number // a file knows a group as one database (D360)
		}
		vias := s.viaProblems(body, live)                                                                                    // names of servers become ids before anything is compared (ops_ports_via.go, D436)
		vias = append(vias, s.placementProblems(placesAt(run.project.ID, envID), body, cmp.Or(live, &domain.Document{}))...) // and where replicas run is as it is saved (ops_placement.go, D511)
		sec := iacSecrets{ctx: ctx, sealer: s.st.Sealer(), ks: ops, projectID: run.project.ID, envID: envID, dry: dry, blind: e != nil && !run.can(authz.Edit, e)}
		ep, ps := iac.PlanEnv(n, envID, base, live, body, iac.Options{Secrets: sec, Env: in.Env})
		ps = append(append(ps, vias...), s.gpuProblems(run.project.ID, body)...) // ops_gpu.go, D381
		if len(ps) == 0 {
			if ps, err = s.vmProblems(ctx, ops, envID, body, ep.Document); err != nil { // machines (ops_vms.go, D368)
				return nil, err
			}
		}
		if len(ps) > 0 {
			var ie *iac.Error
			if errors.As(run.parsed.Locate(n, ps), &ie) {
				problems = append(problems, ie.Problems...)
			}
			continue
		}
		plans = append(plans, ep)
		warnings = append(warnings, iacWarnManaged(&ep, live, managed)...)
	}
	if run.parsed.HasPR() { // validated, not stored: PR environments copy their base (open question in the P2 report)
		body, err := run.parsed.Body(iac.PREnv)
		if err != nil {
			return nil, err
		}
		if _, _, _, ps := iac.Build(body, nil, iac.Options{Lenient: true, Env: in.Env}); len(ps) > 0 {
			var ie *iac.Error
			if errors.As(run.parsed.Locate(iac.PREnv, ps), &ie) {
				problems = append(problems, ie.Problems...)
			}
		}
		warnings = append(warnings, "The pr block was checked but is not applied yet: PR environments are still made as copies of their base environment.")
	}
	if len(problems) > 0 {
		return nil, &iac.Error{Problems: problems}
	}
	return iac.NewPlan(run.project.ID, plans, warnings), nil
}

// plannedOps reads as if the environments of a file had what the file says already.
type plannedOps struct {
	store.Ops
	docs map[string]*domain.Document // by environment id
}

func (o plannedOps) HeadDocuments(ctx context.Context, ids []string) (map[string]*domain.Revision, error) {
	heads, err := o.Ops.HeadDocuments(ctx, ids)
	for id, rev := range heads {
		if doc := o.docs[id]; doc != nil {
			now := *rev
			now.Document = doc
			heads[id] = &now
		}
	}
	return heads, err
}

// iacTaken names the domains and public ports of the file that another service has: apply asks the same
// and refuses. Only for who could apply, because it tells what is in use elsewhere.
// shortcut: two environments that are both new are not compared; apply does it.
func (s *Server) iacTaken(ctx context.Context, ops store.Ops, run *iacRun, plan *iac.Plan) (out []string, err error) {
	var ids []string
	for _, ep := range plan.Environments {
		if ep.EnvironmentID != "" && ep.Changed() {
			ids = append(ids, ep.EnvironmentID)
		}
	}
	heads, err := ops.HeadDocuments(ctx, ids)
	if err != nil {
		return nil, err
	}
	planned := plannedOps{ops, map[string]*domain.Document{}}
	docs := make([]*domain.Document, len(plan.Environments))
	for i, ep := range plan.Environments {
		docs[i] = ep.Document
		if h := heads[ep.EnvironmentID]; h != nil {
			if docs[i], err = domain.OnHA(h.Document, ep.Document); err != nil {
				return nil, err
			}
			planned.docs[ep.EnvironmentID] = docs[i]
		}
	}
	for i, ep := range plan.Environments {
		e, before, may := run.envs[ep.Name], &domain.Document{}, false
		if e == nil {
			e, may = &domain.Environment{ProjectID: run.project.ID, Name: ep.Name}, run.can(authz.Create, nil)
		} else if h := heads[e.ID]; h != nil {
			before, may = h.Document, run.can(authz.Edit, e)
		}
		if !may || !ep.Changed() {
			continue
		}
		for _, check := range []func(context.Context, store.Ops, *domain.Environment, *domain.Document, *domain.Document) error{s.checkPortsAtDeploy, s.checkHostsAtDeploy} {
			var pb *Problem
			if err := check(ctx, planned, e, before, docs[i]); errors.As(err, &pb) {
				out = append(out, "Applying this will be refused. "+pb.Detail)
			} else if err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// iacWarnManaged says which resources the file would delete or change under the
// tool that manages them (D376): both would undo each other for ever.
func iacWarnManaged(ep *iac.EnvPlan, live *domain.Document, managed map[string]iacManagedRec) (out []string) {
	if live == nil || len(ep.Resources) == 0 || len(managed) == 0 {
		return nil
	}
	was := map[string]string{} // key → id
	for id, k := range domain.EffectiveHostnames(live) {
		was[k] = id
	}
	var gone, changed []string
	tool := ""
	for _, r := range ep.Resources {
		m := managed[ep.EnvironmentID+"/"+was[r.Key]].view()
		if m == nil {
			continue
		}
		if tool = iacTool(m.By); r.Change == domain.ResourceRemoved {
			gone = append(gone, r.Key)
		} else {
			changed = append(changed, r.Key)
		}
	}
	if len(gone) > 0 {
		out = append(out, fmt.Sprintf("%s: %s manages %s, and this file does not list it, so applying it deletes what %s made. Leave this environment out of the file, or manage it only here.", ep.Name, tool, strings.Join(gone, ", "), tool))
	}
	if len(changed) > 0 {
		out = append(out, fmt.Sprintf("%s: %s manages %s too, and its next apply undoes these changes. Keep each environment in one of the two.", ep.Name, tool, strings.Join(changed, ", ")))
	}
	return out
}

// iacApply re-plans inside one transaction and writes each changed environment.
func (s *Server) iacApply(ctx context.Context, p *auth.Principal, projectID string, in *IaCApplyInput) (*IaCApplyResult, map[string]*domain.Document, error) {
	res := &IaCApplyResult{Revisions: map[string]int64{}, Deployments: []DeploymentView{}}
	docs := map[string]*domain.Document{}
	autos, err := s.iacAutomations(ctx, p, projectID, &in.IaCFileInput, true)
	if err != nil {
		return nil, nil, err
	}
	planned, err := s.iacPlanFunctions(ctx, p, projectID, in, autos)
	if err != nil {
		return nil, nil, err
	}
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		run, err := s.iacPrepare(ctx, tx, p, projectID, &in.IaCFileInput, authz.Edit)
		if err != nil {
			return err
		}
		if in.Deploy {
			for _, n := range run.targets {
				if e := run.envs[n]; e != nil && !run.can(authz.Deploy, e) {
					return fmt.Errorf("%w: you may not deploy to environment %s (apply without deploy, or ask for the deploy permission)", authz.ErrForbidden, n)
				}
			}
		}
		plan, err := s.iacPlan(ctx, tx, run, &in.IaCFileInput, true)
		if err != nil {
			return err
		}
		plan.AddAutomations(autos.changes)
		res.Plan = plan
		if plan.Hash != in.Hash {
			return stalePlan(plan, in.BaseRevisions)
		}
		if len(plan.Create) > 0 {
			if !in.CreateEnvironments {
				return problem(http.StatusUnprocessableEntity, "environment_missing", "Environments don't exist yet",
					fmt.Sprintf("The file manages %s, which this project does not have. Repeat with \"createEnvironments\": true to create them (kild apply --create-environments), or remove them from the file.", strings.Join(plan.Create, ", ")))
			}
			if !run.can(authz.Create, nil) {
				return fmt.Errorf("%w: you may not create environments in this project", authz.ErrForbidden)
			}
		}
		if plan.Destructive && !in.ConfirmDestructive {
			var gone []string
			for _, e := range plan.Environments {
				for _, r := range e.Resources {
					if r.Change == domain.ResourceRemoved {
						gone = append(gone, r.Key+" in "+e.Name)
					}
				}
			}
			for _, c := range plan.Automations {
				if c.Change == domain.ResourceRemoved {
					gone = append(gone, "automation "+c.Key)
				}
			}
			return confirmRequired(fmt.Sprintf("Destroying %d resource(s) (%s)", len(gone), strings.Join(gone, ", "))+s.andRunsOf(ctx, projectID, plan), `"confirmDestructive": true (kild apply --confirm-destructive)`)
		}
		if !plan.Changes {
			return nil
		}
		// Create missing environments, then build for real (sealing new secrets) and write.
		for _, name := range plan.Create {
			e := &domain.Environment{ProjectID: run.project.ID, Name: name}
			if err := tx.CreateEnvironment(ctx, e, nil); err != nil {
				return err
			}
			run.envs[name] = e
			res.Created = append(res.Created, name)
		}
		final, err := s.iacPlan(ctx, tx, run, &in.IaCFileInput, false)
		if err != nil {
			return err
		}
		for _, ep := range final.Environments {
			if !planned.apply(&ep) {
				return stalePlan(plan, nil)
			}
		}
		msg := in.Message
		if msg == "" {
			msg = "kild apply"
		}
		type written struct {
			e             *domain.Environment
			before, after *domain.Document
		}
		var all []written
		for _, ep := range final.Environments {
			if len(ep.Resources) == 0 && len(ep.Fields) == 0 {
				continue
			}
			e := run.envs[ep.Name]
			head, err := tx.GetRevision(ctx, e.ID, 0)
			if err != nil {
				return err
			}
			if envs.NeedsApproval(e) && !run.can(authz.Manage, e) { // as for a draft (approvalGate); the rights are read already
				return problem(http.StatusConflict, "approval_required", "Approval required",
					fmt.Sprintf("“%s” is protected and its changes need approval from an owner, so nothing in the file was applied. "+
						"Let an owner run this, or use an owner's token in the pipeline. Or leave “%s” out of the file and make the change in the dashboard: Review › Ask for approval.", e.Name, e.Name))
			}
			// sources.github.share (ops_envs_sources.go). shortcut: may read GitHub's repository list inside the tx
			// when the cache is cold and sharing is restricted; move before the tx if applies get slow.
			if err := s.repoGate(ctx, p, run.project.ID, newRepos(head.Document, ep.Document)); err != nil {
				return err
			}
			doc, err := domain.OnHA(head.Document, ep.Document)
			if err != nil {
				return err
			}
			rev, err := tx.AppendRevision(ctx, e.ID, head.Number, doc, msg)
			if err != nil {
				return err
			}
			if rev, err = s.haEdited(ctx, tx, e.ID, head.Document, rev); err != nil {
				return err
			}
			if err := s.emitRevision(ctx, tx, p, e, head.Document, rev); err != nil {
				return err
			}
			if err := tx.Emit(activity.Event(ctx, run.project.ID, activity.Entry{Kind: activity.ChangesApplied, EnvironmentID: e.ID, Revision: rev.Number, Message: in.Message,
				Text: fmt.Sprintf("Applied the project file as revision %d (%d added, %d changed, %d removed)", rev.Number, ep.Add, ep.Change, ep.Destroy)})); err != nil {
				return err
			}
			res.Revisions[ep.Name], docs[e.ID] = rev.Number, rev.Document
			all = append(all, written{e, head.Document, rev.Document})
			if err := tx.PutRecord(ctx, &store.Record{Kind: recIaCFile, ID: e.ID, Scope: "environment", ScopeID: e.ID, Data: mustJSON(map[string]any{})}); err != nil {
				return err
			}
			if in.Deploy {
				deps, err := s.iacDeploy(ctx, tx, e, head.Document, rev, msg)
				if err != nil {
					return err
				}
				res.Deployments = append(res.Deployments, deps...)
			}
		}
		// As for a draft: a port and a domain have one owner on the server (D98, D153). Asked when all
		// are written, because one may move from one environment of the file to another.
		for _, w := range all {
			if err := s.checkPortsAtDeploy(ctx, tx, w.e, w.before, w.after); err != nil {
				return err
			}
			if err := s.checkHostsAtDeploy(ctx, tx, w.e, w.before, w.after); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		res.Failed = s.iacApplyAutomations(ctx, p, projectID, autos)
	}
	return res, docs, err
}

// iacDeploy deploys what a revision changed and stops what it removed, as
// applying staged changes with deploy does.
func (s *Server) iacDeploy(ctx context.Context, tx store.Tx, e *domain.Environment, before *domain.Document, rev *domain.Revision, title string) ([]DeploymentView, error) {
	ctx = deploy.WithTrigger(ctx, deploy.TriggerIaC) // deploy gates may hold IaC applies (core/gates)
	return s.deployChanges(ctx, tx, e, before, rev, title)
}

// stalePlan explains a 409: which environments moved, or that the file differs.
func stalePlan(now *iac.Plan, base map[string]int64) error {
	var moved []string
	for _, e := range now.Environments {
		if was, ok := base[e.Name]; ok && was != e.BaseRevision {
			moved = append(moved, fmt.Sprintf("%s moved from r%d to r%d", e.Name, was, e.BaseRevision))
		}
	}
	why := "The project changed since the plan was made, or the file (or a fromEnv secret) differs from the one planned."
	if len(moved) > 0 {
		why = "Since the plan was made, " + strings.Join(moved, ", ") + "."
	}
	return problem(http.StatusConflict, "plan_stale", "The plan is stale", why+" Nothing was applied. Plan again, review the new plan, then apply it: kild plan, then kild apply.")
}

// iacPull exports environments as a file.
func (s *Server) iacPull(ctx context.Context, ops store.Ops, p *auth.Principal, projectID string, names []string, format string) (*IaCPullResult, error) {
	run, err := s.iacScope(ctx, ops, p, projectID)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		for n := range run.envs {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	var ids []string
	for _, n := range names {
		e := run.envs[n]
		if e == nil {
			have := make([]string, 0, len(run.envs))
			for k := range run.envs {
				have = append(have, k)
			}
			slices.Sort(have)
			return nil, problem(http.StatusNotFound, "not_found", "No such environment", fmt.Sprintf("Project %s has no environment %q that you can read (it has %s).", run.project.Name, n, strings.Join(have, ", ")))
		}
		ids = append(ids, e.ID)
	}
	heads, err := ops.HeadDocuments(ctx, ids)
	if err != nil {
		return nil, err
	}
	bodies := map[string]*iac.Body{}
	for _, n := range names {
		var doc *domain.Document
		if rev := heads[run.envs[n].ID]; rev != nil {
			doc = iac.WithoutPlan(domain.WithoutHA(rev.Document))
		}
		bodies[n] = s.exportFile(doc)
	}
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: run.project.WorkspaceID}, {Scope: config.ScopeProject, ID: run.project.ID}}
	f, base := iac.PullFile(run.project.Name, bodies, iac.SetBaseEnvironment.Get(s.cfg, chain), nil)
	if run.can(authz.Read, nil) {
		if f.Automations, err = s.iacLiveAutomations(ctx, ops, run.project.ID); err != nil {
			return nil, err
		}
	}
	url := s.publicBase(ctx) + iac.SchemaPath
	out := &IaCPullResult{File: f, Environments: names, Base: base, SchemaURL: url}
	if format == "terraform" {
		tp := iac.TerraformProject{ID: run.project.ID, Name: run.project.Name, Description: run.project.Description, URL: s.publicBase(ctx), Kinds: iacKinds(), First: run.first}
		for _, n := range names {
			e := run.envs[n]
			te := iac.TerraformEnvironment{ID: e.ID, Name: n, Protected: e.Protected, Body: bodies[n], Waits: map[string][]string{}}
			if rev := heads[e.ID]; rev != nil {
				doc := domain.WithoutHA(rev.Document)
				keys := domain.EffectiveHostnames(doc)
				for id, r := range doc.Resources {
					for _, d := range r.DependsOn {
						te.Waits[keys[id]] = append(te.Waits[keys[id]], keys[d.Service])
					}
				}
			}
			if e.Protection != nil {
				te.Protection = e.Protection
			}
			tp.Environments = append(tp.Environments, te)
		}
		out.Content = string(iac.Terraform(tp))
		return out, nil
	}
	out.Content = string(iac.Render(f, url, format == "json"))
	return out, nil
}

// iacFail turns file problems into a 422 listing each with its line.
func (s *Server) iacFail(err error) error {
	var ie *iac.Error
	if !errors.As(err, &ie) {
		return s.fail(err)
	}
	p := problem(http.StatusUnprocessableEntity, "iac_invalid", "The project file is not valid",
		fmt.Sprintf("%d problem(s), each listed with its line and how to fix it. Nothing was planned or applied.", len(ie.Problems)))
	for _, pr := range ie.Problems {
		msg := pr.Message
		if pr.Fix != "" {
			msg += " Fix: " + pr.Fix
		}
		p.Errors = append(p.Errors, &huma.ErrorDetail{Location: pr.Where(), Message: msg, Value: pr})
	}
	return p
}
