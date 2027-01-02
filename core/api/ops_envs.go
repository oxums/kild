package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/vars"
)

// NewServiceInput adds a resource to the draft.
type NewServiceInput struct {
	EnvironmentID string              `json:"environmentId,omitempty" doc:"Ignored: the path names the environment."`
	Name          string              `json:"name" minLength:"1" maxLength:"100"`
	Hostname      string              `json:"hostname,omitempty" doc:"DNS label; empty: derived from the name, and kept in step with it."`
	Kind          domain.ResourceKind `json:"kind" enum:"service,function,database,bucket,volume,sandbox,cron,static,queue,kv,vm"`
	Icon          *domain.Icon        `json:"icon,omitempty"`
	Source        *SourceView         `json:"source,omitempty"`
	Config        map[string]any      `json:"config,omitempty" doc:"Default: the kind's schema defaults."`
	Position      *Position           `json:"position,omitempty"`
}

// ResourcePatch edits a resource in the draft. Nil fields are left alone.
type ResourcePatch struct {
	Name            *string            `json:"name,omitempty" minLength:"1" maxLength:"100"`
	Hostname        *string            `json:"hostname,omitempty" doc:"DNS label; \"\" returns to auto (derived from the name)."`
	Icon            *domain.Icon       `json:"icon,omitempty"`
	Source          *SourceView        `json:"source,omitempty"`
	Config          map[string]any     `json:"config,omitempty" doc:"Merged into the config; a null value resets that key."`
	Variables       map[string]*string `json:"variables,omitempty" doc:"Variable edits: null removes the variable. ${{ secret(n) }} and ${{ randomInt(a, b) }} are generated now and stored. Names starting with KILD_ are reserved."`
	SealedVariables map[string]*string `json:"sealedVariables,omitempty" doc:"Write-only variable edits: the value is encrypted at rest and never returned by any API (null removes it)."`
	SharedVariables *[]string          `json:"sharedVariables,omitempty" doc:"Replaces the environment's shared variables attached to this resource, by key."`
	Volumes         []VolumeMount      `json:"volumes,omitempty" doc:"Replaces the attached volumes, in mount order ([] detaches all). At most limits.service.volumes; mount paths unique per service."`
	VolumeGroup     *string            `json:"volumeGroup,omitempty" doc:"Volumes: a size group id to join (its own size goes away), or \"\" to leave (it keeps config.sizeBytes if given, else the group's max)."`
	Files           *[]FileMountInput  `json:"files,omitempty" doc:"Replaces the mounted files, in tab order ([] unmounts all). At most limits.service.files; paths unique per service."`

	// DependsOn: service dependencies (core/gates).
	DependsOn *[]domain.Dependency `json:"dependsOn,omitempty" doc:"Replaces the services it waits for when it starts ([] none). Cycles are refused here (ops_gates.go)."`

	// Bindings: component instances it runs on (D136).
	Bindings map[string]*string `json:"bindings,omitempty" doc:"Binding edits, aspect → component instance id; null or \"\" returns that aspect to the default. Two can be set, on a service, database or cron job: backend (its container backend) and volumeDriver (where its volumes are kept; Kild picks the one that fits the backend when you name none). GET /v1/resources/{id}/backends lists the instances that are usable. Takes effect with the next deploy."`

	files  []domain.FileMount // Files, validated and sealed by prepareFiles
	driver *string            // the volume driver that goes with the backend ("" the default), set by pairDriver
	// template replaces spec.template (a database switching product, ops_db_image.go); not in the API.
	template map[string]any
}

type changeIn struct {
	ID   string `path:"id"`
	Body struct {
		Op         string                          `json:"op" enum:"create,update,delete,shared,group,files"`
		Input      *NewServiceInput                `json:"input,omitempty" doc:"For create."`
		ResourceID string                          `json:"resourceId,omitempty" doc:"For update and delete."`
		Patch      *ResourcePatch                  `json:"patch,omitempty" doc:"For update."`
		Shared     map[string]*SharedVariableInput `json:"shared,omitempty" doc:"For shared: the environment's shared variables to set (null removes one)."`
		Group      *VolumeGroupChange              `json:"group,omitempty" doc:"For group: create, edit or delete a volume size group."`
		Files      map[string]*SharedFileInput     `json:"files,omitempty" doc:"For files: the environment's shared files to set (null removes one and unmounts it everywhere)."`

		RemoveDependencies bool `json:"removeDependencies,omitempty" doc:"For delete: also drop the deleted resource from the dependsOn of every resource that waits for it, staged in the same draft. Without it, deleting a resource others depend on answers 409 has_dependents, listing them in dependents."`
	}
}

type changesetOut struct {
	Status int
	Body   *ChangesetView
}

func (s *Server) registerEnvs() {
	type viewOut struct {
		ETag string `header:"ETag"`
		Body *EnvironmentView
	}
	type viewIn struct {
		ID       string `path:"id" doc:"Object id."`
		Contents bool   `query:"contents" default:"true" doc:"false: leave out the text of files (read one with get-file-content), your draft's raw diff, and the values in other people's drafts."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-environment-view", Method: http.MethodGet, Path: "/v1/environments/{id}/view", Tags: []string{"Canvas"},
		Summary: "Everything the canvas shows", Description: "Resources with layout and status, wires, your draft changeset, and the event seq to subscribe from. One read snapshot, a handful of queries."},
		func(ctx context.Context, in *viewIn) (*viewOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, _, err := s.loadView(ctx, p, e, in.Contents)
			if err != nil {
				return nil, s.fail(err)
			}
			return &viewOut{ETag: etag(fmt.Sprintf("r%d", v.Environment.HeadRevision)), Body: v}, nil
		})

	type posIn struct {
		ID   string `path:"id"`
		Body struct {
			Positions map[string]Position `json:"positions"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "save-positions", Method: http.MethodPut, Path: "/v1/environments/{id}/positions", Tags: []string{"Canvas"},
		Summary: "Move nodes on the canvas", Description: "Positions are per project and never create a revision.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *posIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			pos := make(map[string]domain.Position, len(in.Body.Positions))
			for id, xy := range in.Body.Positions {
				if !strings.HasPrefix(id, domain.PrefixResource+"_") {
					return nil, s.fail(fmt.Errorf("%w: %q is not a resource id", store.ErrInvalid, id))
				}
				pos[id] = domain.Position{X: xy.X, Y: xy.Y}
			}
			return nil, s.fail(s.st.SetPositions(ctx, e.ProjectID, pos))
		})

	// ---- document (infrastructure as code) ----

	type docIn struct {
		ID       string `path:"id"`
		Revision int64  `query:"revision" doc:"Revision number; 0 = head."`
	}
	type docOut struct {
		ETag string `header:"ETag"`
		Body *domain.Revision
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-document", Method: http.MethodGet, Path: "/v1/environments/{id}/document", Tags: []string{"Environments"},
		Summary: "The environment document", Description: "The desired state as JSON. The ETag is the revision; send it as If-Match to PUT."},
		func(ctx context.Context, in *docIn) (*docOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			rev, err := s.st.GetRevision(ctx, in.ID, in.Revision)
			if err != nil {
				return nil, s.fail(err)
			}
			return &docOut{ETag: etag(fmt.Sprintf("r%d", rev.Number)), Body: rev}, nil
		})

	type putDocIn struct {
		ID      string `path:"id"`
		IfMatch string `header:"If-Match" required:"true" doc:"The ETag of the revision this document was based on (\"r<number>\")."`
		Body    struct {
			Document           *domain.Document `json:"document"`
			Message            string           `json:"message,omitempty"`
			ConfirmDestructive bool             `json:"confirmDestructive,omitempty" doc:"Required when the document removes resources."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "put-document", Method: http.MethodPut, Path: "/v1/environments/{id}/document", Tags: []string{"Environments"},
		Summary: "Replace the environment document", Description: "Compare-and-swap on the head revision (If-Match), for imports. Refuses a new domain or public port that another service on this server has. Does not deploy."},
		func(ctx context.Context, in *putDocIn) (*docOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Edit, in.ID)
			if err == nil {
				err = s.approvalGate(ctx, p, e) // protected environments that require approval (ops_envs_protection.go)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			var expect int64
			if _, err := fmt.Sscanf(strings.Trim(strings.TrimPrefix(in.IfMatch, "W/"), `"`), "r%d", &expect); err != nil {
				return nil, problem(http.StatusBadRequest, "bad_if_match", "If-Match not understood", `Send the document's ETag, e.g. If-Match: "r12".`)
			}
			if in.Body.Document == nil {
				return nil, s.fail(fmt.Errorf("%w: document is required", store.ErrInvalid))
			}
			doc := in.Body.Document
			if doc.Resources == nil {
				doc.Resources = map[string]*domain.Resource{}
			}
			if head, err := s.st.GetRevision(ctx, e.ID, 0); err == nil { // sources.github.share (ops_envs_sources.go)
				if err := s.repoGate(ctx, p, e.ProjectID, newRepos(head.Document, doc)); err != nil {
					return nil, s.fail(err)
				}
			}
			var rev *domain.Revision
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				head, err := tx.GetRevision(ctx, e.ID, 0)
				if err != nil {
					return err
				}
				if head.Number != expect {
					return ifMatch(in.IfMatch, fmt.Sprintf("r%d", head.Number))
				}
				diff := domain.Diff(head.Document, doc)
				if removes(diff) && !in.Body.ConfirmDestructive {
					return confirmRequired("Removing resources"+s.andRuns(ctx, e.ProjectID, removed(diff)...), `"confirmDestructive": true`)
				}
				rev, err = tx.AppendRevision(ctx, e.ID, expect, doc, in.Body.Message)
				if err != nil {
					return err
				}
				if rev, err = s.haEdited(ctx, tx, e.ID, head.Document, rev); err != nil { // high-availability groups change as a whole (D360)
					return err
				}
				if err := s.checkPortsAtDeploy(ctx, tx, e, head.Document, rev.Document); err != nil { // one owner on the server, as for a draft (D98)
					return err
				}
				if err := s.checkHostsAtDeploy(ctx, tx, e, head.Document, rev.Document); err != nil { // and for domains (D153)
					return err
				}
				return s.emitRevision(ctx, tx, p, e, head.Document, rev)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.index.put(e.ID, rev.Document)
			return &docOut{ETag: etag(fmt.Sprintf("r%d", rev.Number)), Body: rev}, nil
		})

	type revsIn struct {
		ID string `path:"id"`
		PageQuery
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-revisions", Method: http.MethodGet, Path: "/v1/environments/{id}/revisions", Tags: []string{"Environments"},
		Summary: "Revision history, newest first"},
		func(ctx context.Context, in *revsIn) (*struct {
			Body store.List[*domain.Revision]
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.st.ListRevisions(ctx, in.ID, in.page())
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body store.List[*domain.Revision] }{list}, nil
		})

	// ---- staged changes ----

	huma.Register(s.api, huma.Operation{OperationID: "get-changeset", Method: http.MethodGet, Path: "/v1/environments/{id}/changeset", Tags: []string{"Changes"},
		Summary: "Your staged changes", Description: "204 when nothing is staged."},
		func(ctx context.Context, in *idPath) (*changesetOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, _, err := s.loadView(ctx, p, e, true)
			if err != nil {
				return nil, s.fail(err)
			}
			return csOut(v.Changeset), nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "stage-change", Method: http.MethodPost, Path: "/v1/environments/{id}/changeset/changes", Tags: []string{"Changes"},
		Summary: "Stage a change", Description: "Adds, edits or deletes a resource in your draft. Nothing runs until you apply. Returns the draft (204 when it became empty). " +
			"Deleting a resource that others wait for (dependsOn) answers 409 has_dependents with them listed in dependents; " +
			"send removeDependencies: true to drop those dependencies in the same draft. " +
			"To give a service a public address, put {\"kind\": \"generated\"} (no host) in config.domains: it gets a generated host, <name>-<random>.<ui.forms.domains.base>, " +
			"as Generate domain in its Settings › Networking does, returned in the draft."},
		func(ctx context.Context, in *changeIn) (*changesetOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Stage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.stage(ctx, p, e, in)
			return csOut(v), s.fail(err)
		})

	type discardIn struct {
		ID       string `path:"id"`
		ChangeID string `path:"changeId" doc:"A change id from the draft: a resource id, or <resource id>:<pointer> for one field."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "discard-change", Method: http.MethodDelete, Path: "/v1/environments/{id}/changeset/changes/{changeId}", Tags: []string{"Changes"},
		Summary: "Discard one staged change", Description: "Returns the draft, or 204 when it became empty."},
		func(ctx context.Context, in *discardIn) (*changesetOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Stage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.discard(ctx, p, e, in.ChangeID)
			return csOut(v), s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "discard-changeset", Method: http.MethodDelete, Path: "/v1/environments/{id}/changeset", Tags: []string{"Changes"},
		Summary: "Discard all staged changes", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Stage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.st.Tx(ctx, func(tx store.Tx) error {
				cs, err := myDraft(ctx, tx, p, e.ID)
				if err != nil || cs == nil {
					return err
				}
				if err := tx.DiscardChangeset(ctx, cs.ID); err != nil {
					return err
				}
				return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(e.ID), "changeset.updated", cs.ID, (*ChangesetView)(nil)))
			}))
		})

	type applyIn struct {
		ID      string `path:"id"`
		IfMatch string `header:"If-Match" doc:"Optional \"r<number>\": refuse (412) if the head moved, instead of replaying your changes onto it."`
		Body    struct {
			Message            string   `json:"message,omitempty" maxLength:"2000"`
			Deploy             bool     `json:"deploy" doc:"Deploy what changed. false: apply without redeploying."`
			ConfirmDestructive bool     `json:"confirmDestructive,omitempty" doc:"Required when the changes delete resources."`
			Resources          []string `json:"resources,omitempty" maxItems:"500" doc:"Apply only the staged changes of these resources (ids); the rest stays in your draft. Empty: the whole draft. \"\" names the environment-level changes (shared variables, files, size groups)."`
		}
	}
	type applyOut struct {
		Body struct {
			Revision    int64            `json:"revision"`
			Deployments []DeploymentView `json:"deployments"`
			Warnings    []ImageWarning   `json:"warnings,omitempty" doc:"Deployed services whose image has no build for the architecture they run on (images.platforms.warn): the pull will fail. Only what was looked up before, by a plan or GET /v1/environments/{id}/images/platforms: a deployment does not wait for registries."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "apply-changeset", Method: http.MethodPost, Path: "/v1/environments/{id}/changeset/apply", Tags: []string{"Changes"},
		Summary: "Apply staged changes", Description: "Appends a revision (compare-and-swap on the head; if it moved, your patches are replayed and clashes answer 409 with each conflict). With deploy, starts a deployment per changed resource. " +
			"With resources, only those resources' changes are applied and the rest stays staged (kild service apply, and every CLI edit that applies at once)."},
		func(ctx context.Context, in *applyIn) (*applyOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if !authz.CanApply(p) { // a stage-only token (the assistant, D99): a person applies
				return nil, s.fail(fmt.Errorf("%w: this credential may only stage changes (token scope \"stage\"), never apply them. Open the Changes panel and apply the draft yourself, or use a token with the edit scope", authz.ErrForbidden))
			}
			act := authz.Edit
			if in.Body.Deploy {
				act = authz.Deploy
			}
			e, _, err := s.Authz.Env(ctx, p, act, in.ID)
			if err == nil && in.Body.Deploy {
				_, _, err = s.Authz.Env(ctx, p, authz.Edit, in.ID)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			rev, deps, err := s.apply(ctx, p, e, in.IfMatch, in.Body.Message, in.Body.Deploy, in.Body.ConfirmDestructive, in.Body.Resources)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &applyOut{}
			out.Body.Revision, out.Body.Deployments = rev.Number, deps
			if len(deps) > 0 {
				out.Body.Warnings = s.imageWarnings(ctx, s.knownPlatforms, e.ProjectID, e.ID, rev.Document, func(id string, _ *domain.Resource) bool {
					return slices.ContainsFunc(deps, func(d DeploymentView) bool { return d.ResourceID == id })
				})
			}
			return out, nil
		})
}

func csOut(v *ChangesetView) *changesetOut {
	if v == nil {
		return &changesetOut{Status: http.StatusNoContent}
	}
	return &changesetOut{Status: http.StatusOK, Body: v}
}

func removes(d domain.DocumentDiff) bool {
	for _, r := range d.Resources {
		if r.Change == domain.ResourceRemoved {
			return true
		}
	}
	return false
}

func myDraft(ctx context.Context, ops store.Ops, p *auth.Principal, envID string) (*domain.Changeset, error) {
	drafts, err := ops.ListChangesets(ctx, envID, domain.ChangesetDraft)
	if err != nil {
		return nil, err
	}
	for _, cs := range drafts {
		if cs.AuthorID == p.User.ID {
			return cs, nil
		}
	}
	return nil, nil
}

// viewCtxTx reads what resource views need inside a transaction.
func (s *Server) viewCtxTx(ctx context.Context, ops store.Ops, e *domain.Environment) (*viewCtx, error) {
	head, err := ops.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return nil, err
	}
	layout, err := ops.Layout(ctx, e.ProjectID)
	if err != nil {
		return nil, err
	}
	latest, err := ops.LatestDeployments(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	serving, err := ops.ServingDeployments(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	return &viewCtx{envID: e.ID, head: head.Number, doc: head.Document, applied: head.Document, layout: layout, latest: latest, serving: serving, restart: s.deploy.Restarting, routes: s.deploy.RouteErrors, ports: s.deploy.RoutePorts, switched: s.switches.of, inline: s.inlineMax(), defPort: deploy.DefaultPort(s.cfg, e.ProjectID, e.ID),
		vols: s.volumeUsages(e.ID)}, nil
}

// stage applies one change to the caller's draft and publishes the new draft.
func (s *Server) stage(ctx context.Context, p *auth.Principal, e *domain.Environment, in *changeIn) (*ChangesetView, error) {
	return s.stageOr(ctx, p, e, in, false)
}

// errDry ends the transaction of a change that was only tried.
var errDry = errors.New("dry run")

// stageOr is stage, or with dry only its checks: the draft stays as it is.
func (s *Server) stageOr(ctx context.Context, p *auth.Principal, e *domain.Environment, in *changeIn, dry bool) (*ChangesetView, error) {
	if err := s.repoGate(ctx, p, e.ProjectID, stagedRepos(in)); err != nil { // sources.github.share (ops_envs_sources.go)
		return nil, err
	}
	instant := in.Body.Op == "update" && s.instantApply(ctx, p, e) // before the transaction: it reads settings and rights (D74)
	var backends *backendCheck
	if in.Body.Op == "update" {
		var err error
		if backends, err = s.prepareBackends(ctx, p, e, in.Body.ResourceID, in.Body.Patch); err != nil { // before the transaction: it asks the agent and the components
			return nil, err
		}
	}
	var out *ChangesetView
	var applied *domain.Revision
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		cs, err := tx.OpenChangeset(ctx, e.ID, p.User.ID)
		if err != nil {
			return err
		}
		if len(cs.Patches) == 0 && cs.BaseRevision != e.HeadRevision { // an empty draft starts at what applies now, like a new one: against older settings, setting them again would be no change
			if cs, err = tx.RebaseChangeset(ctx, cs.ID); err != nil {
				return err
			}
		}
		draft, _, err := tx.DraftDocument(ctx, cs.ID)
		if err != nil {
			return err
		}
		var patch domain.Patch
		switch in.Body.Op {
		case "create":
			ni := in.Body.Input
			if ni == nil {
				return fmt.Errorf("%w: create needs input", store.ErrInvalid)
			}
			id := domain.NewID(domain.PrefixResource)
			r := &domain.Resource{Kind: ni.Kind, Name: strings.TrimSpace(ni.Name), Hostname: ni.Hostname}
			if err := uniqueName(draft, r.Name, ""); err != nil {
				return err
			}
			if ni.Icon != nil {
				r.Icon = *ni.Icon
			}
			cfg := ni.Config
			if cfg == nil {
				cfg = defaultConfig(ni.Kind)
			}
			if err := s.checkConfig(ni.Kind, cfg); err != nil {
				return err
			}
			if err := s.settlePlaces(placesAt(e.ProjectID, e.ID), draft, cfg, nil); err != nil { // ops_placement.go, D511
				return err
			}
			if err := s.checkGPUStage(e.ProjectID, nil, cfg); err != nil { // ops_gpu.go, D381
				return err
			}
			if err := s.checkWAFStage(ctx, e, id, cfg); err != nil { // ops_waf.go, D217
				return err
			}
			if err := s.fillGeneratedHosts(ctx, e, r.Name, cfg); err != nil {
				return err
			}
			if err := s.preparePorts(ctx, tx, e, draft, id, &ResourcePatch{Config: cfg}); err != nil {
				return err
			}
			if err := s.prepareHosts(ctx, tx, e, draft, id, &ResourcePatch{Config: cfg}); err != nil {
				return err
			}
			if _, err := s.prepareCompat(ctx, e, nil, draft, id, ni.Kind, cfg); err != nil { // connection strings (ops_compat.go)
				return err
			}
			r.Spec = mustJSON(resourceSpec{Source: ni.Source, Config: cfg})
			patch = domain.Patch{ResourceID: id, Op: domain.PatchPut, Value: mustJSON(r)}
			if ni.Position != nil {
				if err := tx.SetPositions(ctx, e.ProjectID, map[string]domain.Position{id: {X: ni.Position.X, Y: ni.Position.Y}}); err != nil {
					return err
				}
			}
		case "update":
			cur := draft.Resources[in.Body.ResourceID]
			if cur == nil {
				return fmt.Errorf("resource %s: %w", in.Body.ResourceID, store.ErrNotFound)
			}
			if in.Body.Patch == nil {
				return fmt.Errorf("%w: update needs a patch", store.ErrInvalid)
			}
			if err := s.checkConfig(cur.Kind, in.Body.Patch.Config); err != nil {
				return err
			}
			if err := s.settlePlaces(placesAt(e.ProjectID, e.ID), draft, in.Body.Patch.Config, cur); err != nil { // ops_placement.go, D511
				return err
			}
			if err := s.checkReleaseStage(ctx, e, draft, cur, in.Body.Patch.Config); err != nil { // ops_release.go, D196
				return err
			}
			if err := s.checkGPUStage(e.ProjectID, cur, in.Body.Patch.Config); err != nil { // ops_gpu.go, D381
				return err
			}
			if err := s.checkWAFStage(ctx, e, in.Body.ResourceID, in.Body.Patch.Config); err != nil { // ops_waf.go, D217
				return err
			}
			if err := s.prepareVariables(ctx, tx, e, in.Body.ResourceID, in.Body.Patch); err != nil {
				return err
			}
			if err := s.prepareFiles(ctx, tx, e, draft, in.Body.ResourceID, in.Body.Patch); err != nil {
				return err
			}
			if err := s.checkBindings(ctx, tx, p, e, in.Body.ResourceID, cur, in.Body.Patch, backends); err != nil {
				return err
			}
			name := cur.Name
			if in.Body.Patch.Name != nil {
				name = *in.Body.Patch.Name
			}
			if err := s.fillGeneratedHosts(ctx, e, name, in.Body.Patch.Config); err != nil {
				return err
			}
			if err := s.preparePorts(ctx, tx, e, draft, in.Body.ResourceID, in.Body.Patch); err != nil {
				return err
			}
			if err := s.prepareHosts(ctx, tx, e, draft, in.Body.ResourceID, in.Body.Patch); err != nil {
				return err
			}
			var more []domain.Patch // variables that go or come back with a connection string (ops_compat.go)
			if _, ok := in.Body.Patch.Config["compat"]; ok {
				base, err := tx.GetRevision(ctx, e.ID, cs.BaseRevision)
				if err != nil {
					return err
				}
				if more, err = s.prepareCompat(ctx, e, base.Document, draft, in.Body.ResourceID, cur.Kind, in.Body.Patch.Config); err != nil {
					return err
				}
			}
			for _, p := range more {
				if cs, err = tx.AddPatch(ctx, cs.ID, p); err != nil {
					return err
				}
			}
			mp, err := mergePatchOf(draft, in.Body.ResourceID, cur, in.Body.Patch, s.serviceVolumeLimit(e), s.usedFn(e.ID))
			if err != nil {
				return err
			}
			if err := vars.CheckCycles(draft, in.Body.ResourceID, in.Body.Patch.Variables); err != nil {
				return err
			}
			patch = domain.Patch{ResourceID: in.Body.ResourceID, Op: domain.PatchUpdate, Value: mustJSON(mp)}
		case "shared":
			if patch, err = s.sharedPatch(ctx, tx, e, draft, in.Body.Shared); err != nil {
				return err
			}
		case "files":
			fp, err := s.sharedFilesPatches(ctx, tx, e, draft, in.Body.Files)
			if err != nil {
				return err
			}
			patch = fp[0]
			for _, p := range fp[1:] {
				if cs, err = tx.AddPatch(ctx, cs.ID, p); err != nil {
					return err
				}
			}
		case "group":
			gp, err := groupPatches(draft, in.Body.Group, s.usedFn(e.ID))
			if err != nil {
				return err
			}
			patch, gp = gp[len(gp)-1], gp[:len(gp)-1]
			for _, p := range gp {
				if cs, err = tx.AddPatch(ctx, cs.ID, p); err != nil {
					return err
				}
			}
		case "delete":
			if draft.Resources[in.Body.ResourceID] == nil {
				return fmt.Errorf("resource %s: %w", in.Body.ResourceID, store.ErrNotFound)
			}
			patch = domain.Patch{ResourceID: in.Body.ResourceID, Op: domain.PatchDelete}
			// Resources that wait for it (dependsOn) would fail validation at Deploy: refuse, or drop the dependency with removeDependencies.
			dp, err := dependentPatches(draft, in.Body.ResourceID, in.Body.RemoveDependencies)
			if err != nil {
				return err
			}
			for _, p := range dp {
				if cs, err = tx.AddPatch(ctx, cs.ID, p); err != nil {
					return err
				}
			}
			// A deleted volume is detached from its service in the same draft.
			for _, p := range detachPatches(draft, in.Body.ResourceID) {
				if cs, err = tx.AddPatch(ctx, cs.ID, p); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("%w: op must be create, update, delete, shared, group or files", store.ErrInvalid)
		}
		if cs, err = tx.AddPatch(ctx, cs.ID, patch); err != nil {
			return err
		}
		if in.Body.Op == "create" || in.Body.Op == "update" {
			if next, _, err := tx.DraftDocument(ctx, cs.ID); err != nil {
				return err
			} else if err := checkCompatNames(draft, next); err != nil { // private names of connection strings (ops_compat.go)
				return err
			} else if err := s.checkVMStage(ctx, tx, e.ID, patch.ResourceID, next.Resources[patch.ResourceID]); err != nil { // ops_vms.go
				return err
			}
		}
		if dry {
			return errDry
		}
		if instant {
			if cs, applied, err = s.stageInstant(ctx, tx, p, e, cs); err != nil {
				return err
			}
		}
		out, err = s.publishDraft(ctx, tx, e, cs)
		return err
	})
	if errors.Is(err, errDry) {
		return nil, nil
	}
	if err == nil && applied != nil {
		s.index.put(e.ID, applied.Document)
		s.deploy.ResyncRoutes() // router rules and pages (ops_router.go)
	}
	return out, err
}

// publishDraft builds the draft view and emits changeset.updated on the env topic.
func (s *Server) publishDraft(ctx context.Context, tx store.Tx, e *domain.Environment, cs *domain.Changeset) (*ChangesetView, error) {
	vc, err := s.viewCtxTx(ctx, tx, e)
	if err != nil {
		return nil, err
	}
	v, err := s.changesetViewOf(ctx, tx, cs, vc)
	if err != nil {
		return nil, err
	}
	return v, tx.Emit(store.NewEvent(ctx, domain.TopicEnv(e.ID), "changeset.updated", cs.ID, v))
}

func uniqueName(doc *domain.Document, name, selfID string) error {
	for id, r := range doc.Resources {
		if id != selfID && r != nil && strings.EqualFold(r.Name, name) {
			return problem(http.StatusConflict, "name_taken", "That name is taken", fmt.Sprintf("“%s” already exists in this environment.", r.Name))
		}
	}
	return nil
}

// mergePatchOf turns a dashboard ResourcePatch into an RFC 7386 merge patch on the resource.
func mergePatchOf(draft *domain.Document, id string, cur *domain.Resource, rp *ResourcePatch, volumeLimit int, usedOf func(string) int64) (map[string]any, error) {
	mp := map[string]any{}
	spec := map[string]any{}
	if rp.Name != nil {
		name := strings.TrimSpace(*rp.Name)
		if err := uniqueName(draft, name, id); err != nil {
			return nil, err
		}
		mp["name"] = name
	}
	if rp.Hostname != nil {
		h := strings.TrimSpace(*rp.Hostname)
		if h == "" {
			mp["hostname"] = nil // auto: derived from the name again
		} else {
			if !domain.IsDNSLabel(h) {
				return nil, fmt.Errorf("%w: hostname %q must be a DNS label (lowercase letters, digits, '-')", store.ErrInvalid, h)
			}
			for oid, oh := range domain.EffectiveHostnames(draft) {
				if r := draft.Resources[oid]; oid != id && oh == h && r != nil && r.Hostname != "" {
					return nil, problem(http.StatusConflict, "hostname_taken", "Hostname taken", fmt.Sprintf("%s.internal is used by “%s”.", h, r.Name))
				}
			}
			mp["hostname"] = h
		}
	}
	if rp.Icon != nil {
		// Replace the whole icon: a merge patch would keep an old colour the new icon leaves out.
		ic := map[string]any{"kind": rp.Icon.Kind, "value": rp.Icon.Value, "color": nil}
		if rp.Icon.Color != "" {
			ic["color"] = strings.ToLower(rp.Icon.Color)
		}
		mp["icon"] = ic
	}
	if rp.Source != nil {
		spec["source"] = rp.Source
	}
	if rp.template != nil {
		spec["template"] = rp.template
	}
	leaving := rp.VolumeGroup != nil && *rp.VolumeGroup == "" && cur.VolumeGroup != ""
	if rp.Config != nil && !leaving {
		if err := checkResize(cur, rp.Config); err != nil {
			return nil, err
		}
	}
	if rp.VolumeGroup != nil {
		cfg := map[string]any{}
		for k, v := range rp.Config {
			cfg[k] = v
		}
		if err := groupMembership(draft, id, cur, *rp.VolumeGroup, mp, cfg, usedOf); err != nil {
			return nil, err
		}
		rp.Config = cfg
	}
	// Replaced whole, as they were checked: a merge patch would keep a way in, a region, or the model of a GPU, the new one leaves out.
	for _, key := range []string{"access", "placement", "gpu"} {
		a, ok := rp.Config[key]
		if !ok || a == nil {
			continue
		}
		var old struct {
			Config map[string]any `json:"config"`
		}
		if cur != nil {
			_ = json.Unmarshal(cur.Spec, &old)
		}
		var next any
		if err := remarshal(a, &next); err != nil {
			return nil, fmt.Errorf("%w: config.%s: %v", store.ErrInvalid, key, err)
		}
		cfg := make(map[string]any, len(rp.Config))
		for k, v := range rp.Config {
			cfg[k] = v
		}
		cfg[key] = domain.CreateMergePatch(old.Config[key], next)
		rp.Config = cfg
	}
	if len(rp.Config) > 0 {
		spec["config"] = rp.Config
	}
	if rp.Volumes != nil {
		vols, err := checkVolumes(draft, id, cur, rp.Volumes, volumeLimit)
		if err != nil {
			return nil, err
		}
		if len(vols) == 0 {
			mp["volumes"] = nil
		} else {
			mp["volumes"] = vols
		}
	}
	if rp.Files != nil {
		if len(rp.files) == 0 {
			mp["files"] = nil
		} else {
			mp["files"] = rp.files
		}
	}
	if len(spec) > 0 {
		mp["spec"] = spec
	}
	if len(rp.Bindings) > 0 || rp.driver != nil {
		b := bindingsPatch(rp.Bindings) // checked by checkBindings
		if rp.driver != nil {
			b[aspectDriver] = bindingsPatch(map[string]*string{aspectDriver: rp.driver})[aspectDriver]
		}
		mp["bindings"] = b
	}
	if rp.Variables != nil || rp.SealedVariables != nil {
		vs := map[string]any{}
		for k, v := range rp.Variables {
			if v == nil {
				vs[k] = nil
			} else {
				vs[k] = map[string]any{"value": *v, "sealed": nil, "secretRef": nil} // a plain edit unseals: never keep the flag on plaintext
			}
		}
		for k, v := range rp.SealedVariables { // already encrypted by prepareVariables
			if v == nil {
				vs[k] = nil
			} else {
				vs[k] = map[string]any{"value": *v, "sealed": true, "secretRef": nil}
			}
		}
		mp["variables"] = vs
	}
	if rp.SharedVariables != nil {
		mp["sharedVariables"] = *rp.SharedVariables
	}
	if rp.DependsOn != nil { // service dependencies (ops_gates.go)
		if err := checkDependsOn(draft, id, *rp.DependsOn); err != nil {
			return nil, err
		}
		if len(*rp.DependsOn) == 0 {
			mp["dependsOn"] = nil
		} else {
			mp["dependsOn"] = *rp.DependsOn
		}
	}
	return mp, nil
}

// discard drops one change (a whole resource, or one field restored to its base value).
func (s *Server) discard(ctx context.Context, p *auth.Principal, e *domain.Environment, changeID string) (*ChangesetView, error) {
	var out *ChangesetView
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		cs, err := myDraft(ctx, tx, p, e.ID)
		if err != nil {
			return err
		}
		if cs == nil {
			return fmt.Errorf("staged change %s: %w", changeID, store.ErrNotFound)
		}
		resID, ptr, field := strings.Cut(changeID, ":")
		base, err := tx.GetRevision(ctx, e.ID, cs.BaseRevision)
		if err != nil {
			return err
		}
		before, _, err := tx.DraftDocument(ctx, cs.ID)
		if err != nil {
			return err
		}
		baseRes := base.Document.Resources[resID]
		if resID == "" && field && strings.HasPrefix(ptr, "/volumeGroups/") { // a size group: back to the base value
			cs, err = tx.AddPatch(ctx, cs.ID, domain.Patch{Op: domain.PatchUpdate, Value: mustJSON(restorePatch(jsonValue(base.Document), ptr))})
		} else if !field || baseRes == nil {
			cs, err = tx.DiscardPatch(ctx, cs.ID, resID)
		} else {
			cs, err = tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: resID, Op: domain.PatchUpdate, Value: mustJSON(restorePatch(jsonValue(baseRes), ptr))})
		}
		if err != nil {
			return err
		}
		after, _, err := tx.DraftDocument(ctx, cs.ID)
		if err != nil {
			return err
		}
		for _, pt := range compatFollow(base.Document, before, after) { // variables that go or come back with a connection string (ops_compat.go)
			if cs, err = tx.AddPatch(ctx, cs.ID, pt); err != nil {
				return err
			}
		}
		out, err = s.publishDraft(ctx, tx, e, cs)
		return err
	})
	return out, err
}

// apply appends the caller's draft as a revision and, with deploy, starts deployments.
// only (resource ids, "" for environment-level changes) applies just those
// resources' changes; the rest goes back into a fresh draft on the new head.
func (s *Server) apply(ctx context.Context, p *auth.Principal, e *domain.Environment, ifMatchHdr, message string, deploy, confirm bool, only []string) (*domain.Revision, []DeploymentView, error) {
	if err := s.approvalGate(ctx, p, e); err != nil { // protected environments that require approval (ops_envs_protection.go)
		return nil, nil, err
	}
	if err := s.applyRepoGate(ctx, p, e); err != nil { // sources.github.share (ops_envs_sources.go)
		return nil, nil, err
	}
	var rev *domain.Revision
	deps := []DeploymentView{}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		cs, err := myDraft(ctx, tx, p, e.ID)
		if err != nil {
			return err
		}
		if cs == nil || len(cs.Patches) == 0 {
			return problem(http.StatusUnprocessableEntity, "nothing_staged", "Nothing to apply", "Stage a change first.")
		}
		var rest []domain.Patch
		draftMsg := cs.Message
		if len(only) > 0 {
			if cs, rest, err = splitDraft(ctx, tx, cs, only); err != nil {
				return err
			}
		}
		head, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		if err := ifMatch(ifMatchHdr, fmt.Sprintf("r%d", head.Number)); err != nil {
			return err
		}
		_, diff, err := tx.DraftDocument(ctx, cs.ID)
		if err != nil {
			return err
		}
		if removes(diff) && !confirm {
			return confirmRequired("Deleting resources"+s.andRuns(ctx, e.ProjectID, removed(diff)...), `"confirmDestructive": true`)
		}
		if message != "" {
			if err := tx.SetChangesetMessage(ctx, cs.ID, message); err != nil {
				return err
			}
		}
		if rev, err = tx.ApplyChangeset(ctx, cs.ID); err != nil {
			return err
		}
		if rev, err = s.haEdited(ctx, tx, e.ID, head.Document, rev); err != nil { // high-availability groups change as a whole (D360)
			return err
		}
		if err := s.checkPortsAtDeploy(ctx, tx, e, head.Document, rev.Document); err != nil { // another environment took a staged port meanwhile (D98)
			return err
		}
		if err := s.checkHostsAtDeploy(ctx, tx, e, head.Document, rev.Document); err != nil { // another environment took a staged domain meanwhile (D153)
			return err
		}
		if err := tx.Emit(store.NewEvent(ctx, domain.TopicEnv(e.ID), "changeset.updated", cs.ID, (*ChangesetView)(nil))); err != nil {
			return err
		}
		if len(rest) > 0 { // the changes not applied stay staged, now on the new head
			nd, err := tx.OpenChangeset(ctx, e.ID, p.User.ID)
			if err != nil {
				return err
			}
			for _, pt := range rest {
				if nd, err = tx.AddPatch(ctx, nd.ID, pt); err != nil {
					return err
				}
			}
			if draftMsg != "" {
				if err := tx.SetChangesetMessage(ctx, nd.ID, draftMsg); err != nil {
					return err
				}
			}
			if _, err := s.publishDraft(ctx, tx, e, nd); err != nil {
				return err
			}
		}
		if err := s.emitRevision(ctx, tx, p, e, head.Document, rev); err != nil {
			return err
		}
		what := "Applied"
		if deploy {
			what = "Applied and deployed"
		}
		if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: activity.ChangesApplied, EnvironmentID: e.ID, Revision: rev.Number,
			Text: fmt.Sprintf("%s %d staged change(s) as revision %d", what, len(cs.Patches), rev.Number), Message: message})); err != nil {
			return err
		}
		if !deploy {
			return nil
		}
		title := message
		if title == "" {
			title = fmt.Sprintf("Revision %d", rev.Number)
		}
		deps, err = s.deployChanges(ctx, tx, e, head.Document, rev, title) // by impact (D74)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	s.index.put(e.ID, rev.Document)
	s.deploy.ResyncRoutes() // router rules and pages apply without a deploy (ops_router.go)
	return rev, deps, nil
}

// splitDraft keeps only the patches of the resources in only in cs, and
// returns the others. The draft is rebased onto the head first, so both
// halves sit on the same base (a clash is a *domain.ConflictError, as at apply).
func splitDraft(ctx context.Context, tx store.Tx, cs *domain.Changeset, only []string) (*domain.Changeset, []domain.Patch, error) {
	cs, err := tx.RebaseChangeset(ctx, cs.ID)
	if err != nil {
		return nil, nil, err
	}
	want := map[string]bool{}
	for _, id := range only {
		want[id] = true
	}
	var rest []domain.Patch
	dropped := map[string]bool{}
	for _, pt := range cs.Patches {
		if !want[pt.ResourceID] {
			rest = append(rest, pt)
		}
	}
	for _, pt := range rest {
		if !dropped[pt.ResourceID] {
			dropped[pt.ResourceID] = true
			if cs, err = tx.DiscardPatch(ctx, cs.ID, pt.ResourceID); err != nil {
				return nil, nil, err
			}
		}
	}
	if len(cs.Patches) == 0 {
		return nil, nil, problem(http.StatusUnprocessableEntity, "nothing_staged", "Nothing to apply for those resources",
			"Your draft has no staged change for "+strings.Join(only, ", ")+". Stage one first, or apply the whole draft (leave resources out).")
	}
	return cs, rest, nil
}

// emitRevision publishes the canvas-facing events of a new revision: each
// added, changed or removed resource, the wires, and the environment's head.
func (s *Server) emitRevision(ctx context.Context, tx store.Tx, p *auth.Principal, e *domain.Environment, before *domain.Document, rev *domain.Revision) error {
	if err := s.travelling(ctx, tx, e.ID, ""); err != nil { // D379: the settings are going back now
		return err
	}
	vc, err := s.viewCtxTx(ctx, tx, e)
	if err != nil {
		return err
	}
	vc.doc, vc.applied = rev.Document, rev.Document
	topic := domain.TopicEnv(e.ID)
	var evs []domain.Event
	for _, nc := range nodeChanges(before, rev.Document) {
		switch nc.kind {
		case "resource.deleted":
			evs = append(evs, store.NewEvent(ctx, topic, nc.kind, nc.id, map[string]string{"id": nc.id}))
		default:
			evs = append(evs, store.NewEvent(ctx, topic, nc.kind, nc.id, vc.resource(nc.id, rev.Document.Resources[nc.id])))
		}
	}
	if !equalJSON(varWires(before), varWires(rev.Document)) {
		traffic, err := s.trafficRows(ctx, tx, e.ID, time.Now())
		if err != nil {
			return err
		}
		evs = append(evs, store.NewEvent(ctx, topic, "wires.updated", e.ID, wireViews(rev.Document, traffic)))
	}
	// The whole environment, like every other environment.updated: a json payload replaces the
	// client's copy, so {headRevision} alone wiped its name, project and protection.
	env := *e
	env.HeadRevision = rev.Number
	evs = append(evs, store.NewEvent(ctx, topic, "environment.updated", e.ID, &env))
	if err := s.recordVias(ctx, tx, e, before, rev.Document); err != nil { // D436
		return err
	}
	return tx.Emit(evs...)
}

type nodeChange struct{ kind, id string }

// nodeChanges is how the canvas nodes (viewCtx.resources) change between two
// documents, as resource events. An attached volume is no node of its own:
// its card is on its service, so attaching one deletes its node, detaching
// creates it, and a change to it updates the services that mount it.
func nodeChanges(before, after *domain.Document) []nodeChange {
	attachedIn := func(d *domain.Document) map[string]bool {
		m := map[string]bool{}
		for _, r := range d.Resources {
			for _, va := range r.Volumes {
				m[va.Volume] = true
			}
		}
		return m
	}
	ab, aa := attachedIn(before), attachedIn(after)
	node := func(d *domain.Document, att map[string]bool, id string) bool {
		r := d.Resources[id]
		return r != nil && (r.Kind != domain.KindVolume || !att[id])
	}
	changed := map[string]bool{}
	for _, rd := range domain.Diff(before, after).Resources {
		changed[rd.ID] = true
	}
	ids := make([]string, 0, len(before.Resources)+len(after.Resources))
	for id := range before.Resources {
		ids = append(ids, id)
	}
	for id := range after.Resources {
		if before.Resources[id] == nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var out []nodeChange
	for _, id := range ids {
		was, is := node(before, ab, id), node(after, aa, id)
		switch {
		case was && !is:
			out = append(out, nodeChange{"resource.deleted", id})
		case !was && is:
			out = append(out, nodeChange{"resource.created", id})
		case is && (changed[id] || slices.ContainsFunc(after.Resources[id].Volumes, func(va domain.VolumeAttachment) bool { return changed[va.Volume] })):
			out = append(out, nodeChange{"resource.updated", id})
		}
	}
	return out
}

func equalJSON(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}
