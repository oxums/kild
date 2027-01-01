package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/store"
)

// Duplicate and sync environments (docs/11 "Environments and staged changes").

// DuplicateResult is what duplicating an environment made.
type DuplicateResult struct {
	Environment *domain.Environment `json:"environment"`
	Changeset   *ChangesetView      `json:"changeset,omitempty" doc:"mode staged: your draft in the new environment, holding the copy."`
	Revision    int64               `json:"revision,omitempty" doc:"mode apply or deploy: the revision holding the copy."`
	Deployments []DeploymentView    `json:"deployments"`
	Notes       []envs.Note         `json:"notes" doc:"What was not copied as-is (sealed values, custom domains, TCP proxies, data) and what to do about it."`
}

// SyncPreview is what syncing another environment into this one would stage.
type SyncPreview struct {
	From    *domain.Environment `json:"from"`
	To      *domain.Environment `json:"to"`
	Diff    domain.DocumentDiff `json:"diff" doc:"From this environment (your draft, if any) to the source, resource by resource. Resources pair up by name."`
	Notes   []envs.Note         `json:"notes"`
	Removes []string            `json:"removes" doc:"Names of resources a full sync would delete here."`
}

func (s *Server) registerEnvsCopy() {
	tags := []string{"Environments"}

	type dupIn struct {
		ID   string `path:"id"`
		Body struct {
			Name string `json:"name" minLength:"1" maxLength:"63" doc:"The new environment's name, unique in the project."`
			Mode string `json:"mode,omitempty" enum:"staged,apply,deploy" default:"staged" doc:"staged: the copy arrives as your staged changes in the new environment (review, then deploy). apply: applied at once. deploy: applied and every service deployed."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "duplicate-environment", Method: http.MethodPost, Path: "/v1/environments/{id}/duplicate", Tags: tags,
		Summary: "Duplicate an environment", DefaultStatus: http.StatusCreated,
		Description: "Creates a new environment with a copy of this one's resources (new resource ids, same names, canvas positions and settings). " +
			"Sealed values, custom domains and TCP proxies are not copied; generated domains get the new environment's name as a suffix; volumes and databases start empty. " +
			"notes lists each of these. Needs read rights here and create rights on the project (deploy rights for mode deploy)."},
		func(ctx context.Context, in *dupIn) (*struct{ Body *DuplicateResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			src, proj, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			act := authz.Create
			if in.Body.Mode == "deploy" {
				act = authz.Deploy
			}
			if err := s.Authz.Check(ctx, p, act, authz.ProjectResource(proj)); err != nil {
				return nil, s.fail(err)
			}
			name := strings.TrimSpace(in.Body.Name)
			if err := s.freeEnvName(ctx, proj.ID, name); err != nil {
				return nil, s.fail(err)
			}
			out := &DuplicateResult{Deployments: []DeploymentView{}}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				head, err := tx.GetRevision(ctx, src.ID, 0)
				if err != nil {
					return err
				}
				keyed, ids := envs.Rekey(head.Document, envs.FreshIDs)
				doc, notes := envs.Copy(keyed, envs.CopyOptions{DomainSuffix: name, NotHost: config.PublicHost(s.cfg)})
				if err := doc.Validate(); err != nil {
					return fmt.Errorf("%w: the copy is not a valid document: %v", store.ErrInvalid, err)
				}
				out.Notes = notes
				if out.Notes == nil {
					out.Notes = []envs.Note{}
				}
				e := &domain.Environment{ProjectID: proj.ID, Name: name}
				if err := tx.CreateEnvironment(ctx, e, nil); err != nil {
					return err
				}
				out.Environment = e
				if err := previews.CopyPositions(ctx, tx, proj.ID, ids); err != nil {
					return err
				}
				if err := deploy.CopyOwnCaches(ctx, tx, src.ID, e.ID, ids); err != nil { // D481
					return err
				}
				msg := fmt.Sprintf("Duplicated from %s (revision %d)", src.Name, head.Number)
				if err := tx.Emit(activity.Event(ctx, proj.ID, activity.Entry{Kind: "environment.duplicated", EnvironmentID: e.ID,
					Text: fmt.Sprintf("Duplicated %s as %s", src.Name, e.Name), Message: fmt.Sprintf("%d resources, %d notes", len(doc.Resources), len(notes))})); err != nil {
					return err
				}
				if in.Body.Mode == "" || in.Body.Mode == "staged" {
					cs, err := tx.OpenChangeset(ctx, e.ID, p.User.ID)
					if err != nil {
						return err
					}
					for _, pt := range domain.PatchesBetween(domain.NewDocument(), doc) {
						if cs, err = tx.AddPatch(ctx, cs.ID, pt); err != nil {
							return err
						}
					}
					if err := tx.SetChangesetMessage(ctx, cs.ID, msg); err != nil {
						return err
					}
					cs.Message = msg
					out.Changeset, err = s.publishDraft(ctx, tx, e, cs)
					return err
				}
				rev, err := tx.AppendRevision(ctx, e.ID, 1, doc, msg)
				if err != nil {
					return err
				}
				out.Revision = rev.Number
				if in.Body.Mode != "deploy" {
					return nil
				}
				for _, id := range sortedKeys(doc.Resources) {
					if !deployable(doc.Resources[id].Kind) {
						continue
					}
					d, err := s.createDeployment(ctx, tx, e, rev.Number, doc, id, msg)
					if err != nil {
						return err
					}
					out.Deployments = append(out.Deployments, deploymentView(d))
				}
				return nil
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *DuplicateResult }{out}, nil
		})

	type syncQuery struct {
		ID   string `path:"id"`
		From string `query:"from" required:"true" doc:"The environment to sync from (same project)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "preview-sync", Method: http.MethodGet, Path: "/v1/environments/{id}/sync", Tags: tags,
		Summary: "Compare another environment with this one",
		Description: "What syncing from would stage here: new, edited and removed resources, field by field, against your draft when you have one. " +
			"This environment keeps its own sealed values, domains and followed branches. Resources pair up by name."},
		func(ctx context.Context, in *syncQuery) (*struct{ Body *SyncPreview }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			from, to, err := s.syncPair(ctx, in.ID, in.From, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			var out *SyncPreview
			err = s.st.Read(ctx, func(ops store.Ops) error {
				plan, err := s.syncPlan(ctx, ops, p.User.ID, from, to)
				if err != nil {
					return err
				}
				out = &SyncPreview{From: from, To: to, Diff: plan.Diff, Notes: nonNil(plan.Notes), Removes: nonNil(plan.Removes(nil))}
				return nil
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *SyncPreview }{out}, nil
		})

	type syncIn struct {
		ID   string `path:"id"`
		Body struct {
			From      string   `json:"from" minLength:"1" doc:"The environment to sync from (same project)."`
			Resources []string `json:"resources,omitempty" doc:"Ids (in this environment's terms, as the comparison returns them) of the resources to sync. Omitted: every changed resource; an empty list: none (with shared, only the shared fields)."`
			Shared    bool     `json:"shared,omitempty" doc:"Also sync shared variables, environment bindings and size groups."`
			Confirm   string   `json:"confirm,omitempty" doc:"This environment's name. Required when the sync removes resources here or this environment is protected."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "sync-environment", Method: http.MethodPost, Path: "/v1/environments/{id}/sync", Tags: tags,
		Summary: "Stage changes from another environment",
		Description: "Stages the chosen differences from the source into your draft here. Nothing runs until you apply. " +
			"Returns your draft (204 when there was nothing to sync)."},
		func(ctx context.Context, in *syncIn) (*changesetOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			from, to, err := s.syncPair(ctx, in.ID, in.Body.From, authz.Edit)
			if err != nil {
				return nil, s.fail(err)
			}
			var v *ChangesetView
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				plan, err := s.syncPlan(ctx, tx, p.User.ID, from, to)
				if err != nil {
					return err
				}
				gone := plan.Removes(in.Body.Resources)
				if (len(gone) > 0 || to.Protected) && in.Body.Confirm != to.Name {
					what := fmt.Sprintf("Syncing into protected environment “%s”", to.Name)
					if len(gone) > 0 {
						what = fmt.Sprintf("Syncing removes %s from “%s” once applied, which", strings.Join(gone, ", "), to.Name)
					}
					return confirmRequired(what, fmt.Sprintf(`"confirm": %q (the environment name)`, to.Name))
				}
				patches := plan.Patches(in.Body.Resources, in.Body.Shared)
				cs, err := tx.OpenChangeset(ctx, to.ID, p.User.ID)
				if err != nil {
					return err
				}
				for _, pt := range patches {
					if cs, err = tx.AddPatch(ctx, cs.ID, pt); err != nil {
						return err
					}
				}
				if len(cs.Patches) == 0 {
					return tx.DiscardChangeset(ctx, cs.ID)
				}
				if cs.Message == "" {
					msg := "Synced from " + from.Name
					if err := tx.SetChangesetMessage(ctx, cs.ID, msg); err != nil {
						return err
					}
					cs.Message = msg
				}
				v, err = s.publishDraft(ctx, tx, to, cs)
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return csOut(v), nil
		})
}

// syncPair loads both environments of a sync and checks act on the target and read on the source.
func (s *Server) syncPair(ctx context.Context, toID, fromID string, act authz.Action) (from, to *domain.Environment, err error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, err
	}
	to, _, err = s.Authz.Env(ctx, p, act, toID)
	if err != nil {
		return nil, nil, err
	}
	from, _, err = s.Authz.Env(ctx, p, authz.Read, fromID)
	if err != nil {
		return nil, nil, err
	}
	if from.ProjectID != to.ProjectID {
		return nil, nil, problem(http.StatusUnprocessableEntity, "other_project", "Different projects",
			fmt.Sprintf("“%s” and “%s” are in different projects; sync works between environments of one project. To move services across projects, use a template.", from.Name, to.Name))
	}
	if from.ID == to.ID {
		return nil, nil, problem(http.StatusUnprocessableEntity, "same_environment", "Same environment", "Pick another environment to sync from.")
	}
	return from, to, nil
}

// syncPlan compares the source's head with the target as the caller sees it (their draft, or the head).
func (s *Server) syncPlan(ctx context.Context, ops store.Ops, userID string, from, to *domain.Environment) (*envs.SyncPlan, error) {
	src, err := ops.GetRevision(ctx, from.ID, 0)
	if err != nil {
		return nil, err
	}
	head, err := ops.GetRevision(ctx, to.ID, 0)
	if err != nil {
		return nil, err
	}
	target := head.Document
	drafts, err := ops.ListChangesets(ctx, to.ID, domain.ChangesetDraft)
	if err != nil {
		return nil, err
	}
	for _, cs := range drafts {
		if cs.AuthorID == userID && len(cs.Patches) > 0 {
			if target, _, err = ops.DraftDocument(ctx, cs.ID); err != nil {
				return nil, err
			}
		}
	}
	return envs.Plan(src.Document, target, to.Name), nil
}

func (s *Server) freeEnvName(ctx context.Context, projectID, name string) error {
	list, err := s.st.ListEnvironments(ctx, projectID)
	if err != nil {
		return err
	}
	for _, e := range list {
		if strings.EqualFold(e.Name, name) {
			return problem(http.StatusConflict, "name_taken", "That name is taken",
				fmt.Sprintf("This project already has an environment named “%s”. Pick another name, or sync into that environment instead.", e.Name))
		}
	}
	return nil
}

func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}
