package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/envs"
	"github.com/oxums/kild/core/functions"
	"github.com/oxums/kild/core/gates"
	"github.com/oxums/kild/core/iac"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/vars"
)

// One resource of an environment by its key (D376, docs/24-iac-file.md "One
// resource at a time"): what the Terraform provider is built on. A change goes
// through the same checks as a staged one, the same approval as an applied
// draft and the same revision, and never touches anybody's draft.

const (
	recIaCManaged = "iac.managed" // who manages a resource from outside, by <environment>/<resource id>
	recIaCFile    = "iac.file"    // the environment has been changed by a project file, by environment
)

// IaCManaged says what manages a resource from outside the dashboard.
type IaCManaged struct {
	By    string    `json:"by" doc:"What manages it, e.g. terraform."`
	Since time.Time `json:"since"`
}

// iacManagedRec is IaCManaged as stored. Until the request that made the
// resource is repeated after its approval, Asked names who may take it over.
type iacManagedRec struct {
	IaCManaged
	Resource string `json:"resource,omitempty"` // empty for a shared variable
	Asked    string `json:"asked,omitempty"`
}

// IaCResourceState is a resource as the project file writes it.
type IaCResourceState struct {
	Key      string        `json:"key" doc:"Its private hostname without .internal."`
	ID       string        `json:"id"`
	Resource *iac.Resource `json:"resource" doc:"As in the project file. A secret is {\"secret\": true}: its value is never sent."`
	Managed  *IaCManaged   `json:"managed,omitempty"`
}

// IaCEnvironment is a whole environment in one answer, so that a refresh of many resources is one request.
type IaCEnvironment struct {
	Revision        int64              `json:"revision"`
	Resources       []IaCResourceState `json:"resources" nullable:"false"`
	SharedVariables map[string]iac.Var `json:"sharedVariables"`
	ProjectFile     *time.Time         `json:"projectFile,omitempty" doc:"When a project file (kild apply) last changed this environment. Applying it again deletes what it does not list."`
}

// IaCManagedResource is one entry of the list the dashboard reads.
type IaCManagedResource struct {
	ID string `json:"id"`
	IaCManaged
}

// IaCApproval says that a change waits for a person, or would.
type IaCApproval struct {
	Who string `json:"who" doc:"Who can approve it."`
	URL string `json:"url"`
}

// IaCOneResult is what a change of one resource did, or with dryRun would do.
type IaCOneResult struct {
	Change      domain.ResourceChange `json:"change" enum:"added,changed,removed,none"`
	Fields      []domain.FieldChange  `json:"fields" nullable:"false" doc:"Each changed value by JSON Pointer inside the resource; secrets are never shown."`
	State       *IaCResourceState     `json:"state,omitempty" doc:"The resource as it is now. Absent when it was deleted."`
	Revision    int64                 `json:"revision" doc:"The environment's revision: a new one when something changed."`
	Deployments []DeploymentView      `json:"deployments" nullable:"false"`
	Missing     []iac.Missing         `json:"missing,omitempty" nullable:"false" doc:"Only with dryRun: what it names and the environment does not have yet. Without dryRun this is an error (422 reference_missing)."`
	Approval    *IaCApproval          `json:"approval,omitempty" doc:"Only with dryRun: the change would wait for approval. Without dryRun this is an error (409 approval_required), and the change is asked for."`
	Loses       string                `json:"loses,omitempty" doc:"Deleting it loses this data."`
	Warnings    []string              `json:"warnings,omitempty" nullable:"false"`
}

// iacOneOpts are the parts of a request that every kind of change has.
type iacOneOpts struct {
	Secrets   map[string]string `json:"secrets,omitempty" writeOnly:"true" doc:"Secret values by variable name: encrypted, and never sent back. A secret variable that is not here keeps the value it has."`
	Deploy    bool              `json:"deploy,omitempty" doc:"Deploy what changed (and stop what was removed). Needs the deploy permission."`
	DryRun    bool              `json:"dryRun,omitempty" doc:"Check everything and answer what would happen, without changing anything. Needs read access only."`
	Message   string            `json:"message,omitempty" maxLength:"2000" doc:"Revision message."`
	ManagedBy string            `json:"managedBy,omitempty" maxLength:"40" pattern:"^[a-z][a-z0-9-]*$" doc:"Says in the dashboard that this tool manages the resource, e.g. terraform."`
}

// iacOne is one change of one resource or shared variable.
type iacOne struct {
	iacOneOpts
	env, key string
	shared   bool
	remove   bool
	confirm  bool
	create   bool   // If-None-Match: *
	merge    bool   // value is a merge patch
	rename   string // the key it gets
	value    any
	domains  map[string]any // by host: set, or taken away with nil
	who      string         // managedBy, or "the API"
	blind    bool           // a dry run by someone who may not edit
}

func (s *Server) registerIaCResources() {
	tags := []string{"Infrastructure as code"}
	const same = "Checks, permissions, approvals and revisions are those of staged changes. " +
		"Changes to different resources never conflict: when the environment moved meanwhile, the change is made again on its newest revision (iac.resource.retries). Drafts are left alone. " +
		"On an environment that needs approval, a change by someone who may not approve is asked for and answers 409 approval_required; repeating it does not ask again. " +
		"An Idempotency-Key makes repeating safe. A key keeps its answer: to go on after an approval, send the change with a new one."
	errs := []int{404, 409, 412, 422, 428}
	type out struct{ Body *IaCOneResult }
	run := func(ctx context.Context, c iacOne) (*out, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, s.fail(err)
		}
		c.who = c.ManagedBy
		if c.who == "" {
			c.who = "the API"
		}
		res, err := s.iacChange(ctx, p, c)
		if err != nil {
			return nil, s.fail(err)
		}
		return &out{res}, nil
	}

	type envOut struct{ Body *IaCEnvironment }
	huma.Register(s.api, huma.Operation{OperationID: "iac-list-resources", Method: http.MethodGet, Path: "/v1/environments/{id}/iac/resources", Tags: tags,
		Summary: "Every resource of an environment, as in the project file", Description: "The applied resources and shared variables in one answer. Drafts are not in it."},
		func(ctx context.Context, in *idPath) (*envOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.iacEnvironment(ctx, in.ID)
			return &envOut{v}, s.fail(err)
		})

	type managedOut struct {
		Body struct {
			Items []IaCManagedResource `json:"items" nullable:"false"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "iac-list-managed", Method: http.MethodGet, Path: "/v1/environments/{id}/iac/managed", Tags: tags,
		Summary: "Resources that something outside the dashboard manages", Description: "What Terraform or another tool made or changed here with managedBy."},
		func(ctx context.Context, in *idPath) (*managedOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			recs, err := iacManagedBy(ctx, s.st, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			head, err := s.st.GetRevision(ctx, in.ID, 0)
			if err != nil {
				return nil, s.fail(err)
			}
			o := &managedOut{}
			o.Body.Items = []IaCManagedResource{}
			for _, id := range slices.Sorted(maps.Keys(recs)) {
				// A record outlives its resource: Undo brings the resource back with its id.
				if r := recs[id]; r.Asked == "" && head.Document.Resources[r.Resource] != nil {
					o.Body.Items = append(o.Body.Items, IaCManagedResource{ID: r.Resource, IaCManaged: r.IaCManaged})
				}
			}
			return o, nil
		})

	type forgetIn struct {
		ID         string `path:"id"`
		ResourceID string `path:"resourceId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "iac-forget-managed", Method: http.MethodDelete, Path: "/v1/environments/{id}/iac/managed/{resourceId}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Stop saying that a tool manages a resource", Description: "For a resource that was taken out of Terraform's state. Changes nothing about the resource; the next apply that changes it says so again."},
		func(ctx context.Context, in *forgetIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			if err := s.st.DeleteRecord(ctx, recIaCManaged, in.ID+"/"+in.ResourceID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, s.fail(err)
			}
			return nil, nil
		})

	type keyIn struct {
		ID  string `path:"id"`
		Key string `path:"key" doc:"The resource's key: its private hostname without .internal."`
	}
	type stateOut struct{ Body *IaCResourceState }
	huma.Register(s.api, huma.Operation{OperationID: "iac-get-resource", Method: http.MethodGet, Path: "/v1/environments/{id}/iac/resources/{key}", Tags: tags,
		Summary: "One resource, as in the project file"},
		func(ctx context.Context, in *keyIn) (*stateOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.iacEnvironment(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			for i := range v.Resources {
				if v.Resources[i].Key == in.Key {
					return &stateOut{&v.Resources[i]}, nil
				}
			}
			return nil, s.fail(fmt.Errorf("resource %s: %w", in.Key, store.ErrNotFound))
		})

	type putOneIn struct {
		ID          string `path:"id"`
		Key         string `path:"key" doc:"The resource's key: its private hostname without .internal."`
		IfNoneMatch string `header:"If-None-Match" enum:"*," doc:"\"*\": create only. Answers 409 already_exists when the key is taken."`
		Body        IaCResourceInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "iac-put-resource", Method: http.MethodPut, Path: "/v1/environments/{id}/iac/resources/{key}", Tags: tags,
		Summary: "Create or replace one resource", Description: "The rest of the environment stays as it is. " + same, Errors: errs},
		func(ctx context.Context, in *putOneIn) (*out, error) {
			return run(ctx, iacOne{iacOneOpts: in.Body.opts(), env: in.ID, key: in.Key, create: in.IfNoneMatch == "*", value: jsonValue(in.Body.Resource)})
		})
	type patchOneIn struct {
		ID   string `path:"id"`
		Key  string `path:"key"`
		Body IaCResourcePatch
	}
	huma.Register(s.api, huma.Operation{OperationID: "iac-patch-resource", Method: http.MethodPatch, Path: "/v1/environments/{id}/iac/resources/{key}", Tags: tags,
		Summary: "Change parts of one resource", Description: "An RFC 7386 merge patch over the resource: what it does not mention stays, null takes a value away, lists are replaced whole. " + same, Errors: errs},
		func(ctx context.Context, in *patchOneIn) (*out, error) {
			patch := in.Body.Resource
			if patch == nil {
				patch = map[string]any{} // nothing, and not null: that would take the whole resource away
			}
			return run(ctx, iacOne{iacOneOpts: in.Body.opts(), env: in.ID, key: in.Key, merge: true, rename: in.Body.Key, value: jsonValue(patch), domains: in.Body.Domains})
		})
	type delIn struct {
		ID      string `path:"id"`
		Key     string `path:"key"`
		Confirm bool   `query:"confirmDestructive" doc:"Required: deleting a resource cannot be undone."`
		Deploy  bool   `query:"deploy" doc:"Stop what runs of it now. Needs the deploy permission."`
		DryRun  bool   `query:"dryRun"`
		Message string `query:"message" maxLength:"2000"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "iac-delete-resource", Method: http.MethodDelete, Path: "/v1/environments/{id}/iac/resources/{key}", Tags: tags,
		Summary: "Delete one resource", Description: "Answers 428 without confirmDestructive, and says what is lost. A volume that a service still uses answers 409 volume_attached. " + same, Errors: errs},
		func(ctx context.Context, in *delIn) (*out, error) {
			return run(ctx, iacOne{iacOneOpts: iacOneOpts{Deploy: in.Deploy, DryRun: in.DryRun, Message: in.Message}, env: in.ID, key: in.Key, remove: true, confirm: in.Confirm})
		})

	type varIn struct {
		ID   string `path:"id"`
		Name string `path:"name"`
	}
	type varOut struct{ Body iac.Var }
	huma.Register(s.api, huma.Operation{OperationID: "iac-get-shared-variable", Method: http.MethodGet, Path: "/v1/environments/{id}/iac/shared-variables/{name}", Tags: tags,
		Summary: "One shared variable, as in the project file"},
		func(ctx context.Context, in *varIn) (*varOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.iacEnvironment(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if x, ok := v.SharedVariables[in.Name]; ok {
				return &varOut{x}, nil
			}
			return nil, s.fail(fmt.Errorf("shared variable %s: %w", in.Name, store.ErrNotFound))
		})
	type putVarIn struct {
		ID          string `path:"id"`
		Name        string `path:"name"`
		IfNoneMatch string `header:"If-None-Match" enum:"*," doc:"\"*\": create only."`
		Body        IaCSharedVariableInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "iac-put-shared-variable", Method: http.MethodPut, Path: "/v1/environments/{id}/iac/shared-variables/{name}", Tags: tags,
		Summary: "Set one shared variable", Description: "The rest of the environment stays as it is. " + same, Errors: errs},
		func(ctx context.Context, in *putVarIn) (*out, error) {
			b := in.Body
			c := iacOne{iacOneOpts: iacOneOpts{Deploy: b.Deploy, DryRun: b.DryRun, Message: b.Message, ManagedBy: b.ManagedBy}, env: in.ID, key: in.Name, shared: true, create: in.IfNoneMatch == "*",
				value: iac.Var{Value: b.Value, Scope: b.Scope, Secret: b.Secret}}
			if b.Secret && b.Value != "" {
				c.Secrets, c.value = map[string]string{in.Name: b.Value}, iac.Var{Scope: b.Scope, Secret: true}
			}
			return run(ctx, c)
		})
	type delVarIn struct {
		ID      string `path:"id"`
		Name    string `path:"name"`
		Deploy  bool   `query:"deploy" doc:"Deploy what read it."`
		DryRun  bool   `query:"dryRun"`
		Message string `query:"message" maxLength:"2000"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "iac-delete-shared-variable", Method: http.MethodDelete, Path: "/v1/environments/{id}/iac/shared-variables/{name}", Tags: tags,
		Summary: "Delete one shared variable", Description: "Answers 422 while a resource has it attached. " + same, Errors: errs},
		func(ctx context.Context, in *delVarIn) (*out, error) {
			return run(ctx, iacOne{iacOneOpts: iacOneOpts{Deploy: in.Deploy, DryRun: in.DryRun, Message: in.Message}, env: in.ID, key: in.Name, shared: true, remove: true})
		})
}

// IaCResourceInput creates or replaces a resource. Huma ignores embedded input
// structs, so the options are written out (also below).
type IaCResourceInput struct {
	Resource  *iac.Resource     `json:"resource" doc:"The whole resource as in the project file (kind, spec, variables, volumes…). What it leaves out goes back to its default, only a volume keeps its size: volumes only grow."`
	Secrets   map[string]string `json:"secrets,omitempty" writeOnly:"true" doc:"Secret values by variable name: encrypted, and never sent back. A secret variable that is not here keeps the value it has."`
	Deploy    bool              `json:"deploy,omitempty" doc:"Deploy what changed. Needs the deploy permission."`
	DryRun    bool              `json:"dryRun,omitempty" doc:"Check everything and answer what would happen, without changing anything. Needs read access only."`
	Message   string            `json:"message,omitempty" maxLength:"2000" doc:"Revision message."`
	ManagedBy string            `json:"managedBy,omitempty" maxLength:"40" pattern:"^[a-z][a-z0-9-]*$" doc:"Says in the dashboard that this tool manages the resource, e.g. terraform."`
}

func (b IaCResourceInput) opts() iacOneOpts {
	return iacOneOpts{b.Secrets, b.Deploy, b.DryRun, b.Message, b.ManagedBy}
}

// IaCResourcePatch changes parts of a resource.
type IaCResourcePatch struct {
	Resource  map[string]any    `json:"resource,omitempty" doc:"A merge patch over the resource as GET answers it. A variable set to {\"value\": \"…\", \"secret\": null} keeps its scope."`
	Key       string            `json:"key,omitempty" maxLength:"63" doc:"Another key for it: its private hostname changes, and nothing is made anew."`
	Domains   map[string]any    `json:"domains,omitempty" doc:"Web domains by host, set without touching the others: {\"shop.example.com\": {\"kind\": \"custom\", \"targetPort\": 8080}}; null takes one away."`
	Secrets   map[string]string `json:"secrets,omitempty" writeOnly:"true" doc:"Secret values by variable name: encrypted, and never sent back. Other secrets keep the value they have."`
	Deploy    bool              `json:"deploy,omitempty" doc:"Deploy what changed. Needs the deploy permission."`
	DryRun    bool              `json:"dryRun,omitempty" doc:"Check everything and answer what would happen, without changing anything. Needs read access only."`
	Message   string            `json:"message,omitempty" maxLength:"2000" doc:"Revision message."`
	ManagedBy string            `json:"managedBy,omitempty" maxLength:"40" pattern:"^[a-z][a-z0-9-]*$" doc:"Says in the dashboard that this tool manages the resource, e.g. terraform."`
}

func (b IaCResourcePatch) opts() iacOneOpts {
	return iacOneOpts{b.Secrets, b.Deploy, b.DryRun, b.Message, b.ManagedBy}
}

// IaCSharedVariableInput sets a shared variable.
type IaCSharedVariableInput struct {
	Value     string               `json:"value,omitempty" doc:"The value; may hold ${{ service.VAR }} references. With secret it is encrypted and never sent back; empty with secret keeps the stored one."`
	Secret    bool                 `json:"secret,omitempty"`
	Scope     domain.VariableScope `json:"scope,omitempty" enum:"build,run,"`
	Deploy    bool                 `json:"deploy,omitempty" doc:"Deploy what reads it. Needs the deploy permission."`
	DryRun    bool                 `json:"dryRun,omitempty" doc:"Check everything without changing anything. Needs read access only."`
	Message   string               `json:"message,omitempty" maxLength:"2000"`
	ManagedBy string               `json:"managedBy,omitempty" maxLength:"40" pattern:"^[a-z][a-z0-9-]*$"`
}

// iacEnvironment reads an environment in three queries.
func (s *Server) iacEnvironment(ctx context.Context, envID string) (*IaCEnvironment, error) {
	head, err := s.st.GetRevision(ctx, envID, 0)
	if err != nil {
		return nil, err
	}
	managed, err := iacManagedBy(ctx, s.st, envID)
	if err != nil {
		return nil, err
	}
	doc := domain.WithoutHA(head.Document)
	body := s.exportFile(doc)
	ids := map[string]string{}
	for id, k := range domain.EffectiveHostnames(doc) {
		ids[k] = id
	}
	out := &IaCEnvironment{Revision: head.Number, Resources: []IaCResourceState{}, SharedVariables: body.SharedVariables}
	if out.SharedVariables == nil {
		out.SharedVariables = map[string]iac.Var{}
	}
	for _, key := range slices.Sorted(maps.Keys(body.Resources)) {
		out.Resources = append(out.Resources, IaCResourceState{Key: key, ID: ids[key], Resource: body.Resources[key], Managed: managed[envID+"/"+ids[key]].view()})
	}
	switch rec, err := s.st.GetRecord(ctx, recIaCFile, envID); {
	case err == nil:
		out.ProjectFile = &rec.UpdatedAt
	case !errors.Is(err, store.ErrNotFound):
		return nil, err
	}
	return out, nil
}

func (r iacManagedRec) view() *IaCManaged {
	if r.By == "" || r.Asked != "" {
		return nil
	}
	return &r.IaCManaged
}

// iacManagedBy reads the records of environments by <environment>/<resource id>
// (<environment>/shared/<name> for shared variables).
func iacManagedBy(ctx context.Context, ops store.Ops, envIDs ...string) (map[string]iacManagedRec, error) {
	out := map[string]iacManagedRec{}
	if len(envIDs) == 0 {
		return out, nil
	}
	p := store.Page{Limit: 500}
	for {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: recIaCManaged, Scope: "environment", ScopeIDs: envIDs}, p)
		if err != nil {
			return nil, err
		}
		for _, rec := range l.Items {
			var r iacManagedRec
			if err := remarshal(rec.Data, &r); err != nil {
				return nil, err
			}
			out[rec.ID] = r
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

// iacWaiting leaves out drafts of a tool's changes that nobody is asked about
// any more: they are kept only to say why they were rejected.
func iacWaiting(ctx context.Context, ops store.Ops, envID string, drafts []*domain.Changeset) ([]*domain.Changeset, error) {
	made := func(cs *domain.Changeset) bool {
		return strings.HasPrefix(cs.AuthorID, domain.IaCDraft) && len(cs.Patches) > 0
	}
	if !slices.ContainsFunc(drafts, made) {
		return drafts, nil
	}
	open, err := envs.ListRequests(ctx, ops, envID, envs.RequestOpen)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(drafts), func(cs *domain.Changeset) bool {
		return made(cs) && !slices.ContainsFunc(open, func(r *envs.ChangeRequest) bool { return r.ChangesetID == cs.ID })
	}), nil
}

// errDryRun rolls a planned change back.
var errDryRun = errors.New("dry run")

// iacChange makes one change, again on a newer head when another change came first.
func (s *Server) iacChange(ctx context.Context, p *auth.Principal, c iacOne) (*IaCOneResult, error) {
	act := authz.Edit
	if c.DryRun {
		act = authz.Read
	} else if !authz.CanApply(p) {
		return nil, fmt.Errorf("%w: this token may only read or stage, and a change made here is applied at once. Use a token with the edit scope: kild tokens create --scope read,edit,deploy", authz.ErrForbidden)
	}
	e, _, err := s.Authz.Env(ctx, p, act, c.env)
	if err != nil {
		return nil, err
	}
	if c.DryRun && len(c.Secrets) > 0 {
		_, _, err := s.Authz.Env(ctx, p, authz.Edit, e.ID)
		c.blind = err != nil
	}
	if c.Deploy && !c.DryRun {
		if _, _, err := s.Authz.Env(ctx, p, authz.Deploy, e.ID); err != nil {
			return nil, err
		}
	}
	gate := s.approvalGate(ctx, p, e) // ops_envs_protection.go
	var gp *Problem
	if gate != nil && (!errors.As(gate, &gp) || gp.Code != "approval_required") {
		return nil, gate
	}
	// Outside the transaction: these ask GitHub, the agent and the components.
	head, err := s.st.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return nil, err
	}
	pl, err := s.iacPlanOne(ctx, s.st, e, domain.WithoutHA(head.Document), c, true)
	if err != nil {
		return nil, err
	}
	var bind iacBind
	if !c.shared && !c.remove {
		if bind, err = s.iacBindings(ctx, e, pl); err != nil {
			return nil, err
		}
		if err := s.repoGate(ctx, p, e.ProjectID, newRepos(pl.live, pl.Document)); err != nil {
			return nil, err
		}
	}
	fns := iacPrepared{}
	var notes []string
	if !c.shared && !c.remove {
		var ps []iac.Problem
		if notes, ps, err = fns.prepare(ctx, s, e, &pl.EnvPlan); err != nil {
			return nil, err
		} else if len(ps) > 0 {
			return nil, iacOneProblem(c.key, iacWithin(ps, pl.Resources[0].Key))
		}
	}
	retries, wait := iac.SetResourceRetries.Get(s.cfg, config.Instance), iac.SetResourceRetryWait.Get(s.cfg, config.Instance)
	for try := 0; ; try++ {
		w := iacWrite{s: s, p: p, e: e, c: c, bind: bind, fns: fns, notes: notes, gated: gate != nil}
		err := s.st.Tx(ctx, func(tx store.Tx) error { return w.run(ctx, tx) })
		var se huma.StatusError
		switch {
		case errors.Is(err, errDryRun):
			return w.res, nil
		case err == nil:
			if w.after != nil {
				w.after()
			}
			if w.held != nil {
				return nil, w.held
			}
			return w.res, nil
		case !errors.Is(err, store.ErrConflict) || errors.As(err, &se):
			return nil, err
		case try >= retries:
			return nil, problem(http.StatusConflict, "environment_busy", "The environment keeps changing",
				fmt.Sprintf("Other changes to “%s” came first %d times in a row, so this one was not made. Run it again, or allow more tries: kild config set iac.resource.retries %d", e.Name, try+1, min(2*retries+10, 100)))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(float64(wait) * float64(try+1) * (0.5 + rand.Float64()))): //nolint:gosec // spreads retries
		}
	}
}

// iacBind is what had to be asked of others about a change of bindings and volumes.
type iacBind struct {
	backends *backendCheck
	driver   *string // the volume driver that goes with the backend (pairDriver)
}

func (s *Server) iacBindings(ctx context.Context, e *domain.Environment, pl *iacPlanned) (out iacBind, err error) {
	rp := pl.patch()
	if v := rp.Bindings[functions.Aspect]; v != nil && *v != "" && pl.cur().Kind == domain.KindFunction {
		if _, err := s.fn.Capabilities(ctx, *v); err != nil { // as when the editor saves it
			return out, problem(http.StatusConflict, "runner_unreachable", "Runner not reachable", err.Error())
		}
	}
	out.backends, err = s.backendsFor(ctx, e, pl.live, pl.id, pl.cur(), rp)
	out.driver = rp.driver
	return out, err
}

// iacPlanned is a change worked out on one document.
type iacPlanned struct {
	iac.EnvPlan
	live    *domain.Document // the document it was worked out on, without what a high-availability group adds
	id      string           // the resource's; empty for a shared variable
	missing []iac.Missing
	was     string           // its key before, when that changes
	unnamed *domain.Document // live as it was before that
}

// refresh works out again what changes.
func (pl *iacPlanned) refresh() {
	pl.Refresh(pl.live)
	iacHideSecrets(&pl.EnvPlan)
	if pl.was == "" {
		return
	}
	key := domain.EffectiveHostnames(pl.Document)[pl.id]
	if len(pl.Resources) == 0 {
		r := pl.Document.Resources[pl.id]
		pl.Resources, pl.Change = []iac.ResourceChange{{Key: key, Name: r.Name, Kind: r.Kind, Change: domain.ResourceChanged}}, 1
	}
	pl.Resources[0].Fields = append([]domain.FieldChange{{Path: "/key", Before: pl.was, After: key}}, pl.Resources[0].Fields...)
}

// iacPlanOne works a change out on live. dry seals nothing.
func (s *Server) iacPlanOne(ctx context.Context, ops store.Ops, e *domain.Environment, live *domain.Document, c iacOne, dry bool) (*iacPlanned, error) {
	o := iac.Options{Secrets: iacSecrets{ctx: ctx, sealer: s.st.Sealer(), ks: ops, projectID: e.ProjectID, envID: e.ID, dry: dry, blind: c.blind}, Env: c.Secrets}
	pl := &iacPlanned{live: live}
	if c.shared {
		var v *iac.Var
		if !c.remove {
			x, _ := c.value.(iac.Var)
			x, ps := iacSecret(c.key, x, live.SharedVariables, c.Secrets)
			if len(ps) > 0 {
				return nil, iacOneProblem(c.key, ps)
			}
			v = &x
		} else if _, ok := live.SharedVariables[c.key]; !ok {
			return nil, fmt.Errorf("shared variable %s: %w", c.key, store.ErrNotFound)
		}
		var ps []iac.Problem
		if pl.EnvPlan, pl.missing, ps = iac.PlanShared(e.Name, e.ID, 0, live, c.key, v, o); len(ps) > 0 {
			return nil, iacOneProblem(c.key, ps)
		}
		iacHideSecrets(&pl.EnvPlan)
		return pl, nil
	}
	if c.rename != "" && c.rename != c.key {
		if iac.KeyID(live, c.key) != "" {
			doc, ps := iac.Renamed(live, c.key, c.rename)
			if len(ps) > 0 {
				return nil, iacOneProblem(c.key, ps)
			}
			before := iacReaders(live, iac.KeyID(live, c.key))
			after := iacReaders(doc, iac.KeyID(live, c.key))
			if lost := slices.DeleteFunc(before, func(k string) bool { return slices.Contains(after, k) }); len(lost) > 0 {
				pl.Warnings = append(pl.Warnings, fmt.Sprintf("These variables name %s and will be empty: %s. Write %s there.", c.key, strings.Join(lost, ", "), c.rename))
			}
			pl.unnamed, pl.live, live, pl.was = live, doc, doc, c.key
		}
		c.key = c.rename // or it has that key already, and this is a repeat
	}
	pl.id = iac.KeyID(live, c.key)
	if pl.id == "" && (c.remove || c.merge) {
		return nil, fmt.Errorf("resource %s in environment %s: %w", c.key, e.Name, store.ErrNotFound)
	}
	var r *iac.Resource
	var ps []iac.Problem
	if !c.remove {
		if c.merge {
			r, ps = iac.Merged(live, c.key, c.value)
		} else {
			r, ps = iac.Checked(c.key, c.value)
		}
		if len(ps) == 0 {
			ps = iacDomains(r, c.domains)
		}
		if len(ps) == 0 {
			ps = s.iacFill(e, r, live.Resources[pl.id], c)
		}
		if len(ps) > 0 {
			return nil, iacOneProblem(c.key, ps)
		}
	}
	warnings := pl.Warnings
	pl.EnvPlan, pl.id, pl.missing, ps = iac.PlanOne(e.Name, e.ID, 0, live, c.key, r, o)
	if len(ps) > 0 {
		return nil, iacOneProblem(c.key, ps)
	}
	pl.Warnings = append(warnings, pl.Warnings...)
	pl.refresh()
	return pl, nil
}

// iacDomains sets single domains by host: two changes to the domains of one
// service at the same time must not undo each other, and a list is replaced whole.
func iacDomains(r *iac.Resource, set map[string]any) []iac.Problem {
	if len(set) == 0 {
		return nil
	}
	cfg, _ := r.Spec["config"].(map[string]any)
	list, _ := cfg["domains"].([]any)
	at := map[string]int{}
	for i, raw := range list {
		if m, _ := raw.(map[string]any); m != nil {
			h, _ := m["host"].(string)
			at[deploy.CanonHost(h)] = i
		}
	}
	list = slices.Clone(list)
	for _, host := range slices.Sorted(maps.Keys(set)) {
		h := deploy.CanonHost(host)
		i, had := at[h]
		m, _ := set[host].(map[string]any)
		switch {
		case h == "" || set[host] != nil && m == nil:
			return []iac.Problem{{Path: "/domains/" + host, Message: "A domain is an object by its host name.", Fix: `Like {"shop.example.com": {"kind": "custom"}}, or null to take it away.`}}
		case set[host] == nil && had:
			list[i] = nil
		case set[host] == nil:
		default:
			m = maps.Clone(m)
			if m["host"] = h; had {
				list[i] = m
			} else {
				at[h], list = len(list), append(list, m)
			}
		}
	}
	list = slices.DeleteFunc(list, func(v any) bool { return v == nil })
	if r.Spec == nil {
		r.Spec = map[string]any{}
	}
	if cfg == nil {
		cfg = map[string]any{}
		r.Spec["config"] = cfg
	}
	if cfg["domains"] = list; len(list) == 0 {
		delete(cfg, "domains")
	}
	return nil
}

// iacFill adds the secret values that came beside the resource, and what the
// server keeps for itself.
func (s *Server) iacFill(e *domain.Environment, r *iac.Resource, live *domain.Resource, c iacOne) []iac.Problem {
	var ps []iac.Problem
	used := map[string]bool{}
	for i, f := range r.Files {
		if f.FromEnv != "" {
			at := fmt.Sprintf("/files/%d/fromEnv", i)
			_, maxBytes := s.fileLimits(e)
			if content, ok := c.Secrets[f.FromEnv]; !ok {
				ps = append(ps, iac.Problem{Path: at, Message: fmt.Sprintf("The content of %s is to come from %s, which was not sent.", f.Path, f.FromEnv), Fix: "Send it under secrets."})
			} else if err := checkContent(f.Path, content, f.Encoding, maxBytes); err != nil {
				ps = append(ps, iac.Problem{Path: at, Message: strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": ")})
			}
			used[f.FromEnv] = true
		}
	}
	var have map[string]domain.Variable
	if live != nil {
		have = live.Variables
		// Which driver has a volume's data goes with the backend (pairDriver); a request that does not know it says nothing about it.
		if d := live.Bindings[aspectDriver]; d != "" && r.Bindings[aspectDriver] == "" {
			r.Bindings = maps.Clone(r.Bindings)
			if r.Bindings == nil {
				r.Bindings = map[string]string{}
			}
			r.Bindings[aspectDriver] = d
		}
	}
	for name := range c.Secrets {
		if used[name] {
			continue
		}
		if r.Variables == nil {
			r.Variables = map[string]iac.Var{}
		}
		r.Variables[name] = iac.Var{Secret: true, Scope: r.Variables[name].Scope}
	}
	for _, name := range slices.Sorted(maps.Keys(r.Variables)) {
		v, bad := iacSecret(name, r.Variables[name], have, c.Secrets)
		r.Variables[name], ps = v, append(ps, bad...)
	}
	b := &iac.Body{Resources: map[string]*iac.Resource{c.key: r}}
	vias := s.viaProblems(b, &domain.Document{Resources: map[string]*domain.Resource{c.key: live}})
	if deploy.GPUOf(live).Count == 0 { // else it has one, and may be changed in other ways
		vias = append(vias, s.gpuProblems(e.ProjectID, b)...)
	}
	return append(ps, iacWithin(append(s.placementProblems(placesAt(e.ProjectID, e.ID), b, nil), vias...), c.key)...)
}

func iacWithin(ps []iac.Problem, key string) []iac.Problem {
	for i := range ps {
		ps[i].Path = strings.TrimPrefix(ps[i].Path, "/resources/"+key)
	}
	return ps
}

// iacSecret says where a secret's value comes from: sent with the request, generated once, or kept.
func iacSecret(name string, v iac.Var, live map[string]domain.Variable, sent map[string]string) (iac.Var, []iac.Problem) {
	bad := func(msg, fix string) (iac.Var, []iac.Problem) {
		return v, []iac.Problem{{Path: "/variables/" + name, Message: msg, Fix: fix}}
	}
	if v.FromEnv != "" {
		return bad("fromEnv is for the project file, which is read on your machine.", "Send the value under secrets.")
	}
	val, ok := sent[name]
	switch {
	case ok && val == "":
		return bad(fmt.Sprintf("The secret %s was sent empty.", name), "Give it a value, or leave it out to keep the one it has.")
	case ok && slices.ContainsFunc(vars.Parse(val), func(r vars.Ref) bool { return r.Func != "" }):
		return iac.Var{Secret: true, Scope: v.Scope, Value: val}, nil // ${{ secret(32) }}: generated once, then kept
	case ok:
		return iac.Var{Secret: true, Scope: v.Scope, FromEnv: name}, nil
	case v.Secret && v.Value == "" && !vars.IsSealed(live[name]):
		return bad(fmt.Sprintf("The secret %s has no value here yet, so there is none to keep.", name), "Send its value under secrets, or \"${{ secret(32) }}\" to have one generated.")
	}
	return v, nil
}

// iacHideSecrets words a new secret for a request, which has no environment variables.
func iacHideSecrets(ep *iac.EnvPlan) {
	hide := func(fs []domain.FieldChange) {
		for i := range fs {
			if t, ok := fs[i].After.(string); ok && strings.HasPrefix(t, "«new value from $") {
				fs[i].After = "«new value»"
			}
		}
	}
	hide(ep.Fields)
	for _, r := range ep.Resources {
		hide(r.Fields)
	}
}

// iacOneProblem is a 422 whose detail says everything, for tools that show nothing else.
func iacOneProblem(key string, ps []iac.Problem) error {
	var lines []string
	p := problem(http.StatusUnprocessableEntity, "iac_invalid", key+" is not valid", "")
	for _, pr := range ps {
		msg := pr.Message
		if pr.Path != "" && pr.Path != "/" {
			msg = iac.Dotted(pr.Path) + ": " + msg
		}
		if pr.Fix != "" {
			msg += " " + pr.Fix
		}
		lines = append(lines, msg)
		p.Errors = append(p.Errors, &huma.ErrorDetail{Location: pr.Path, Message: msg})
	}
	p.Detail = strings.Join(lines, "\n")
	return p
}

// cur is the resource before the change; for a new one, what it is and nothing set.
func (pl *iacPlanned) cur() *domain.Resource {
	if r := pl.live.Resources[pl.id]; r != nil {
		return r
	}
	r := pl.Document.Resources[pl.id]
	return &domain.Resource{Kind: r.Kind, Name: r.Name}
}

// patch is the change as the dashboard would stage it, for the checks they share.
func (pl *iacPlanned) patch() *ResourcePatch {
	cur, next := pl.cur(), pl.Document.Resources[pl.id]
	rp := &ResourcePatch{Config: map[string]any{}}
	was, now := specOf(cur).Config, specOf(next).Config
	for k, v := range now {
		if !reflect.DeepEqual(v, was[k]) {
			rp.Config[k] = v
		}
	}
	for k := range was {
		if _, ok := now[k]; !ok {
			rp.Config[k] = nil
		}
	}
	for _, a := range domain.BindingAspects {
		if v := next.Bindings[a]; v != cur.Bindings[a] {
			if rp.Bindings == nil {
				rp.Bindings = map[string]*string{}
			}
			rp.Bindings[a] = &v
		}
	}
	if !slices.Equal(cur.Volumes, next.Volumes) {
		rp.Volumes = []VolumeMount{}
		for _, va := range next.Volumes {
			rp.Volumes = append(rp.Volumes, VolumeMount{Volume: va.Volume, MountPath: va.MountPath})
		}
	}
	if cur.VolumeGroup != next.VolumeGroup {
		rp.VolumeGroup = &next.VolumeGroup
	}
	return rp
}

// iacCheck is everything staging checks and fills in (generated names, public ports) for a changed resource.
func (s *Server) iacCheck(ctx context.Context, tx store.Tx, p *auth.Principal, e *domain.Environment, pl *iacPlanned, bind iacBind) error {
	cur, rp, r := pl.cur(), pl.patch(), pl.Document.Resources[pl.id]
	if err := s.checkConfig(r.Kind, rp.Config); err != nil {
		return err
	}
	if err := s.settlePlaces(placesAt(e.ProjectID, e.ID), pl.Document, rp.Config, cur); err != nil {
		return err
	}
	if cur.VolumeGroup == "" && r.VolumeGroup == "" {
		if err := checkResize(cur, rp.Config); err != nil {
			return err
		}
		if r.Kind == domain.KindVolume && pl.live.Resources[pl.id] == nil && rp.Config["sizeBytes"] == nil {
			rp.Config["sizeBytes"] = defaultConfig(r.Kind)["sizeBytes"] // as in the dashboard: without a size nothing can say that it is nearly full
		}
	}
	if err := s.checkReleaseStage(ctx, e, pl.live, cur, rp.Config); err != nil {
		return err
	}
	if err := s.checkWAFStage(ctx, e, pl.id, rp.Config); err != nil {
		return err
	}
	if cur.Kind == domain.KindFunction {
		delete(rp.Bindings, functions.Aspect) // iacBindings asked it
	}
	if err := s.checkBindings(ctx, tx, p, e, pl.id, cur, rp, bind.backends); err != nil {
		return err
	}
	keepGeneratedHosts(specOf(cur).Config, rp.Config)
	if err := s.fillGeneratedHosts(ctx, e, r.Name, rp.Config); err != nil {
		return err
	}
	if err := s.preparePorts(ctx, tx, e, pl.live, pl.id, rp); err != nil {
		return err
	}
	if err := s.prepareHosts(ctx, tx, e, pl.live, pl.id, rp); err != nil {
		return err
	}
	if v, ok := rp.Config["compat"]; ok {
		cfg := map[string]any{"compat": domain.CreateMergePatch(specOf(cur).Config["compat"], v)}
		if v == nil {
			cfg["compat"] = nil
		}
		gone, err := s.prepareCompat(ctx, e, nil, pl.live, pl.id, r.Kind, cfg)
		if err != nil {
			return err
		}
		for _, pt := range gone { // staging takes these variables out of the other services; this changes one resource only
			if o := pl.live.Resources[pt.ResourceID]; o != nil {
				pl.Warnings = append(pl.Warnings, fmt.Sprintf("%s still reads the connection string of %s, which this turns off. Take those variables out of it.", o.Name, r.Name))
			}
		}
	}
	before := pl.live
	if pl.was != "" {
		before = pl.unnamed
	}
	if err := checkCompatNames(before, pl.Document); err != nil {
		return err
	}
	if len(rp.Volumes) > 0 {
		vols, err := checkVolumes(pl.Document, pl.id, r, rp.Volumes, s.serviceVolumeLimit(e))
		if err != nil {
			return err
		}
		r.Volumes = vols // mount paths cleaned
	}
	if rp.VolumeGroup != nil {
		// A size that is said stays, as in the project file: a group does not use it, and it is what the volume has when it leaves.
		size := specOf(r).Config["sizeBytes"]
		if size != nil {
			rp.Config["sizeBytes"] = size
		}
		if err := groupMembership(pl.live, pl.id, cur, *rp.VolumeGroup, map[string]any{}, rp.Config, s.usedFn(e.ID)); err != nil {
			return err
		}
		if size != nil {
			rp.Config["sizeBytes"] = size
		}
	}
	if !reflect.DeepEqual(cur.Files, r.Files) || len(rp.Volumes) > 0 {
		if err := s.checkFileMounts(e, pl.Document, r); err != nil {
			return err
		}
	}
	if d := bind.driver; d != nil {
		if r.Bindings == nil {
			r.Bindings = map[string]string{}
		}
		if r.Bindings[aspectDriver] = *d; *d == "" {
			delete(r.Bindings, aspectDriver)
		}
	}
	if len(rp.Config) > 0 { // what was filled in
		spec := map[string]any{}
		if len(r.Spec) > 0 {
			if err := remarshal(r.Spec, &spec); err != nil {
				return err
			}
		}
		cfg, _ := spec["config"].(map[string]any)
		if cfg == nil {
			cfg = map[string]any{}
			spec["config"] = cfg
		}
		for k, v := range rp.Config {
			if cfg[k] = v; v == nil {
				delete(cfg, k)
			}
		}
		if len(cfg) == 0 {
			delete(spec, "config")
		}
		r.Spec = mustJSON(spec)
	}
	pl.refresh()
	return nil
}

// keepGeneratedHosts gives a generated domain without a host the one it has:
// whoever writes {"kind": "generated"} again does not want another address.
func keepGeneratedHosts(was, now map[string]any) {
	old, _ := was["domains"].([]any)
	list, _ := now["domains"].([]any)
	taken := map[string]bool{}
	for _, raw := range list {
		if m, _ := raw.(map[string]any); m != nil {
			h, _ := m["host"].(string)
			taken[h] = true
		}
	}
	for _, raw := range list {
		m, _ := raw.(map[string]any)
		if h, _ := m["host"].(string); m == nil || m["kind"] != "generated" || h != "" {
			continue
		}
		for _, o := range old {
			om, _ := o.(map[string]any)
			h, _ := om["host"].(string)
			if h == "" || taken[h] || om["kind"] != "generated" || cfgNum(om, "port") != cfgNum(m, "port") || m["via"] != nil && m["via"] != om["via"] {
				continue
			}
			m["host"], taken[h] = h, true
			if om["via"] != nil {
				m["via"] = om["via"]
			}
			break
		}
	}
}

// iacWrite is one try of a change, inside one transaction.
type iacWrite struct {
	s     *Server
	p     *auth.Principal
	e     *domain.Environment
	c     iacOne
	bind  iacBind
	fns   iacPrepared // what the function's runner wrote
	notes []string    // and what it warned about
	gated bool        // p's changes here need somebody's approval

	res   *IaCOneResult
	held  error  // it waits for approval: committed, but not done
	after func() // once committed
}

func (w *iacWrite) run(ctx context.Context, tx store.Tx) error {
	s, e, c := w.s, w.e, w.c
	head, err := tx.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return err
	}
	live := domain.WithoutHA(head.Document)
	id := iac.KeyID(live, c.key)
	if id == "" && c.rename != "" {
		id = iac.KeyID(live, c.rename)
	}
	_, exists := live.SharedVariables[c.key]
	recID := e.ID + "/shared/" + c.key
	if !c.shared {
		exists, recID = id != "", e.ID+"/"+id
	}
	var rec iacManagedRec
	if exists {
		switch r, err := tx.GetRecord(ctx, recIaCManaged, recID); {
		case err == nil:
			if err := remarshal(r.Data, &rec); err != nil {
				return err
			}
		case !errors.Is(err, store.ErrNotFound):
			return err
		}
		if c.create && rec.Asked != w.p.User.ID { // else: made by the approval of what this caller asked for
			what := "A resource"
			if r := live.Resources[id]; r != nil && !c.shared {
				what = "A " + string(r.Kind)
			} else if c.shared {
				what = "A shared variable"
			}
			return problem(http.StatusConflict, "already_exists", "It already exists", fmt.Sprintf("%s with the key %s is already in “%s”, so it was not made again and nothing was changed. Take over the one that is there, or use another key.", what, c.key, e.Name))
		}
	}
	pl, err := w.plan(ctx, tx, live)
	if err != nil {
		return err
	}
	res := &IaCOneResult{Change: "none", Fields: pl.Fields, Revision: head.Number, Deployments: []DeploymentView{}, Warnings: pl.Warnings}
	w.res = res
	if len(pl.Resources) > 0 {
		res.Change, res.Fields = pl.Resources[0].Change, pl.Resources[0].Fields
	} else if len(pl.Fields) > 0 {
		res.Change = domain.ResourceChanged
		if !exists {
			res.Change = domain.ResourceAdded
		} else if c.remove {
			res.Change = domain.ResourceRemoved
		}
	}
	if res.Fields == nil {
		res.Fields = []domain.FieldChange{}
	}
	if c.remove && !c.shared {
		r := live.Resources[id]
		res.Loses = iacData(r)
		if readers := iacReaders(live, id); len(readers) > 0 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("These variables still read values of %s and will be empty: %s.", c.key, strings.Join(readers, ", ")))
		}
		if !c.confirm && !c.DryRun {
			what := "Deleting " + string(r.Kind) + " “" + r.Name + "”" + w.s.andRuns(ctx, w.e.ProjectID, id)
			if res.Loses != "" {
				what += " also deletes " + res.Loses + ", and"
			}
			return confirmRequired(what, "?confirmDestructive=true")
		}
	}
	if c.rename != "" {
		c.key = c.rename
	}
	if !c.shared && !c.remove {
		res.State = &IaCResourceState{Key: c.key, ID: pl.id, Resource: s.exportFile(pl.Document).Resources[c.key], Managed: rec.view()}
	}
	changed := pl.Changed()
	if c.DryRun {
		res.Missing = pl.missing
		if w.gated && changed {
			who, err := s.iacApprovers(ctx, tx, e)
			if err != nil {
				return err
			}
			res.Approval = &IaCApproval{Who: who, URL: s.iacEnvURL(ctx, e)}
		}
		return errDryRun
	}
	if len(pl.missing) > 0 {
		return iacMissing(c.key, pl.missing)
	}
	save := iacManagedRec{IaCManaged: IaCManaged{By: c.ManagedBy, Since: time.Now().UTC().Truncate(time.Second)}}
	if !c.shared {
		save.Resource = pl.id
		recID = e.ID + "/" + pl.id
	}
	if save.By == "" { // a change by someone else does not end it
		save.By = rec.By
	}
	if rec.By == save.By && !rec.Since.IsZero() {
		save.Since = rec.Since
	}
	putRec := func(r iacManagedRec) error {
		if r.By == "" && r.Asked == "" && rec.Asked == "" {
			return nil
		}
		return tx.PutRecord(ctx, &store.Record{Kind: recIaCManaged, ID: recID, Scope: "environment", ScopeID: e.ID, Data: mustJSON(r)})
	}
	if !changed {
		if rec != save && !c.remove {
			if err := putRec(save); err != nil {
				return err
			}
		}
		if res.State != nil {
			res.State.Managed = save.view()
		}
		return nil
	}
	if w.gated {
		return w.ask(ctx, tx, head, func(id string) error { // a new resource gets its id in the draft
			if exists {
				return nil
			}
			save.Asked = w.p.User.ID
			if !c.shared {
				save.Resource, recID = id, e.ID+"/"+id
			}
			return putRec(save)
		})
	}

	doc, err := domain.OnHA(head.Document, pl.Document)
	if err != nil {
		return err
	}
	verb := map[domain.ResourceChange]string{domain.ResourceAdded: "added", domain.ResourceRemoved: "removed"}[res.Change]
	if verb == "" {
		verb = "changed"
	}
	what := fmt.Sprintf("%s %s %s", iacTool(c.who), verb, c.key)
	msg := firstNonEmpty(c.Message, what)
	rev, err := tx.AppendRevision(ctx, e.ID, head.Number, doc, msg)
	if err != nil {
		return err
	}
	if rev, err = s.haEdited(ctx, tx, e.ID, head.Document, rev); err != nil {
		return err
	}
	if err := s.checkPortsAtDeploy(ctx, tx, e, head.Document, rev.Document); err != nil {
		return err
	}
	if err := s.checkHostsAtDeploy(ctx, tx, e, head.Document, rev.Document); err != nil {
		return err
	}
	if err := s.emitRevision(ctx, tx, w.p, e, head.Document, rev); err != nil {
		return err
	}
	if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: activity.ChangesApplied, EnvironmentID: e.ID, Revision: rev.Number, Message: c.Message,
		Text: fmt.Sprintf("%s, as revision %d", what, rev.Number)})); err != nil {
		return err
	}
	if c.remove {
		if err := tx.DeleteRecord(ctx, recIaCManaged, recID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	} else if err := putRec(save); err != nil {
		return err
	}
	res.Revision = rev.Number
	if res.State != nil {
		res.State.Managed = save.view()
	}
	if c.Deploy {
		if res.Deployments, err = s.iacDeploy(ctx, tx, e, head.Document, rev, msg); err != nil {
			return err
		}
	}
	w.after = func() {
		doc := rev.Document
		if now, err := s.st.GetRevision(ctx, e.ID, 0); err == nil { // another change may have come after it already
			doc = now.Document
		}
		s.index.put(e.ID, doc)
		s.deploy.ResyncRoutes() // router rules and pages apply without a deploy (ops_router.go)
	}
	return nil
}

// plan works the change out on live and runs the checks of staging on it.
func (w *iacWrite) plan(ctx context.Context, tx store.Tx, live *domain.Document) (*iacPlanned, error) {
	pl, err := w.s.iacPlanOne(ctx, tx, w.e, live, w.c, w.c.DryRun)
	if err != nil || w.c.shared {
		return pl, err
	}
	if !w.c.remove {
		if !w.fns.apply(&pl.EnvPlan) {
			return nil, problem(http.StatusConflict, "environment_busy", "The function changed meanwhile",
				fmt.Sprintf("Somebody else changed %s in “%s” while its runner checked this change, so it was not made. Run it again.", w.c.key, w.e.Name))
		}
		pl.Warnings = append(pl.Warnings, w.notes...)
		return pl, w.s.iacCheck(ctx, tx, w.p, w.e, pl, w.bind)
	}
	r := live.Resources[pl.id]
	for _, o := range live.Resources {
		if o != nil && slices.ContainsFunc(o.Volumes, func(va domain.VolumeAttachment) bool { return va.Volume == pl.id }) {
			return nil, problem(http.StatusConflict, "volume_attached", "Volume in use", fmt.Sprintf("“%s” is attached to “%s”, so it was not deleted. Detach it there first, or delete “%s” before it.", r.Name, o.Name, o.Name))
		}
	}
	var pb *Problem
	if _, err = dependentPatches(live, pl.id, false); errors.As(err, &pb) {
		pb.Detail, _, _ = strings.Cut(pb.Detail, " Remove the dependency")
		pb.Detail += " Delete them first (in Terraform: they need depends_on), or take the dependency out in their Settings › Starts after."
	}
	return pl, err
}

// ask puts the change into a draft of its own and asks for its approval, once.
// It commits, and w.held is what the caller is told.
func (w *iacWrite) ask(ctx context.Context, tx store.Tx, head *domain.Revision, made func(id string) error) error {
	s, e, c := w.s, w.e, w.c
	author := domain.IaCDraft + w.p.User.ID
	who, err := s.iacApprovers(ctx, tx, e)
	if err != nil {
		return err
	}
	held := func(asked string) error {
		w.held = problem(http.StatusConflict, "approval_required", "Approval required",
			fmt.Sprintf("“%s” is protected, so the change to %s was not made. %s %s can approve it under Change requests: %s\nWhen it is approved, run this again: it goes on from there and does not ask twice.", e.Name, c.key, asked, who, s.iacEnvURL(ctx, e)))
		return nil
	}
	cs, err := tx.OpenChangeset(ctx, e.ID, author)
	if err != nil {
		return err
	}
	var last *envs.ChangeRequest // of this draft
	all, err := envs.ListRequests(ctx, tx, e.ID, "")
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(all, func(r *envs.ChangeRequest) bool { return r.ChangesetID == cs.ID }); i >= 0 {
		last = all[i]
	}
	open := last != nil && last.State == envs.RequestOpen
	// plan works the change out on the draft; nil when the draft has it already.
	plan := func() (*domain.Document, *iacPlanned, error) {
		draft, _, err := tx.DraftDocument(ctx, cs.ID)
		if err != nil {
			return nil, nil, err
		}
		pl, err := w.plan(ctx, tx, domain.WithoutHA(draft)) // renamed there already: no change
		if c.remove && errors.Is(err, store.ErrNotFound) {
			return draft, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		if !pl.Changed() {
			return draft, nil, nil
		}
		return draft, pl, nil
	}
	fresh := func() error { // what was asked before is over
		if err := tx.DiscardChangeset(ctx, cs.ID); err != nil {
			return err
		}
		if open {
			now := time.Now().UTC()
			last.State, last.DecidedAt = envs.RequestWithdrawn, &now
			if err := envs.SaveRequest(ctx, tx, last); err != nil {
				return err
			}
		}
		last, open = nil, false
		cs, err = tx.OpenChangeset(ctx, e.ID, author)
		return err
	}
	if len(cs.Patches) > 0 && last != nil && last.State == envs.RequestRejected {
		draft, pl, err := plan()
		if err != nil {
			return err
		}
		if pl == nil { // the very change that was rejected: say so once, then it can be asked for again
			if c.shared { // one patch holds them all: this one goes back to what it was
				back := draft.Clone()
				delete(back.SharedVariables, c.key)
				if v, ok := head.Document.SharedVariables[c.key]; ok {
					if back.SharedVariables == nil {
						back.SharedVariables = map[string]domain.Variable{}
					}
					back.SharedVariables[c.key] = v
				}
				for _, pt := range domain.PatchesBetween(draft, back) {
					if cs, err = tx.AddPatch(ctx, cs.ID, pt); err != nil {
						return err
					}
				}
			} else {
				id := iac.KeyID(domain.WithoutHA(draft), c.key)
				if id == "" {
					id = iac.KeyID(domain.WithoutHA(head.Document), c.key)
				}
				if cs, err = tx.DiscardPatch(ctx, cs.ID, id); err != nil {
					return err
				}
			}
			if _, diff, err := tx.DraftDocument(ctx, cs.ID); err != nil {
				return err
			} else if diff.Empty() {
				if err := tx.DiscardChangeset(ctx, cs.ID); err != nil {
					return err
				}
			}
			why := last.Reason
			if why == "" {
				why = "no reason was given"
			}
			w.held = problem(http.StatusConflict, "approval_rejected", "The change was rejected",
				fmt.Sprintf("The change to %s in “%s” was not made: whoever looked at it rejected it (%s). Change it and run this again. Running it again as it is asks once more.", c.key, e.Name, why))
			return nil
		}
	}
	if len(cs.Patches) > 0 && !open {
		if err := fresh(); err != nil {
			return err
		}
	}
	if len(cs.Patches) == 0 && cs.BaseRevision != head.Number || len(cs.Patches) > 0 {
		var ce *domain.ConflictError
		switch cs2, err := tx.RebaseChangeset(ctx, cs.ID); {
		case err == nil:
			cs = cs2
		case errors.As(err, &ce): // someone changed the same values meanwhile
			if err := fresh(); err != nil {
				return err
			}
		default:
			return err
		}
	}
	draft, pl, err := plan()
	if err != nil {
		return err
	}
	if pl == nil && open {
		return held("Kild has asked for it already.")
	}
	if pl != nil {
		doc, err := domain.OnHA(draft, pl.Document)
		if err != nil {
			return err
		}
		for _, pt := range domain.PatchesBetween(draft, doc) {
			if cs, err = tx.AddPatch(ctx, cs.ID, pt); err != nil {
				return err
			}
		}
		if err := made(pl.id); err != nil {
			return err
		}
	}
	r := last
	if !open {
		r = &envs.ChangeRequest{EnvironmentID: e.ID, ProjectID: e.ProjectID, ChangesetID: cs.ID, AuthorID: w.p.User.ID, State: envs.RequestOpen}
		if err := s.gates.Stamp(ctx, tx, r, e); err != nil {
			return err
		}
	}
	r.Changes, r.Deploy, r.Approvals = len(cs.Patches), r.Deploy || c.Deploy, nil // who said yes to less has not said yes to this
	r.Message = firstNonEmpty(c.Message, fmt.Sprintf("%s: %d change(s)", iacTool(c.who), r.Changes))
	if err := tx.SetChangesetMessage(ctx, cs.ID, r.Message); err != nil {
		return err
	}
	if err := envs.SaveRequest(ctx, tx, r); err != nil {
		return err
	}
	if !open {
		if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "changes.requested", EnvironmentID: e.ID,
			Text: fmt.Sprintf("Asked for approval of changes to %s made with %s", e.Name, iacTool(c.who)), Message: c.Message})); err != nil {
			return err
		}
		w.after = func() { s.notifyRequest(ctx, e, r, w.p.User.Name) }
	}
	if _, err := s.publishDraft(ctx, tx, e, cs); err != nil {
		return err
	}
	return held("Kild asked for its approval.")
}

func iacTool(who string) string {
	if who == "" {
		return "Kild"
	}
	return strings.ToUpper(who[:1]) + who[1:]
}

func (s *Server) iacEnvURL(ctx context.Context, e *domain.Environment) string {
	return s.publicBase(ctx) + "/p/" + e.ProjectID + "/e/" + e.ID
}

// iacApprovers names who may approve changes to e.
func (s *Server) iacApprovers(ctx context.Context, ops store.Ops, e *domain.Environment) (string, error) {
	pol, err := gates.GetPolicy(ctx, ops, e.ID)
	if err != nil {
		return "", err
	}
	a := pol.Approval
	if a == nil || !a.Enabled || len(a.Users) == 0 && len(a.Roles) == 0 {
		return "An owner of the project", nil
	}
	users, err := ops.GetUsers(ctx, a.Users)
	if err != nil {
		return "", err
	}
	var names []string
	for _, id := range a.Users {
		if u := users[id]; u != nil {
			names = append(names, authorView(id, u).Name)
		}
	}
	for _, r := range a.Roles {
		names = append(names, "anyone with the role "+r)
	}
	if len(names) == 0 {
		return "An owner of the project", nil
	}
	return upperFirst(strings.Join(names, " or ")), nil
}

func iacMissing(key string, ms []iac.Missing) error {
	p := problem(http.StatusUnprocessableEntity, "reference_missing", key+" names something that is not there", "")
	var lines []string
	for _, m := range ms {
		lines = append(lines, m.Message)
		p.Errors = append(p.Errors, &huma.ErrorDetail{Location: m.Path, Message: m.Message, Value: m})
	}
	p.Detail = strings.Join(lines, "\n") + "\nNothing was changed. Make what is missing first (in Terraform: depends_on), or correct the name."
	return p
}

// iacData says what data goes with a resource.
func iacData(r *domain.Resource) string {
	switch r.Kind {
	case domain.KindVolume:
		return "every file on the volume"
	case domain.KindDatabase:
		return "the database, with everything in it that is not on a volume of its own"
	case domain.KindBucket:
		return "every object in the bucket"
	case domain.KindQueue:
		return "every message in the queue"
	case domain.KindKV:
		return "every key in the store"
	}
	return ""
}

// iacReaders are the variables of others that read one of id's, like web.DATABASE_URL.
func iacReaders(doc *domain.Document, id string) []string {
	res, keys := vars.NewResolver(doc), domain.EffectiveHostnames(doc)
	out := map[string]bool{}
	for rid := range doc.Resources {
		if rid == id {
			continue
		}
		res.Edges(rid, func(from, to string) {
			if strings.HasPrefix(to, id+"/") {
				out[keys[rid]+strings.Replace(strings.TrimPrefix(from, rid), "/", ".", 1)] = true
			}
		})
	}
	return slices.Sorted(maps.Keys(out))
}
