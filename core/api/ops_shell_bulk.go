package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
)

var setBulkMax = config.NewInt("api.bulk.max_resources", 100,
	config.Desc("Most resources per bulk action", "A bulk redeploy, restart, stop or delete takes at most this many resources at once."), config.Range(1, 10_000))

// BulkResult is what happened to one resource.
type BulkResult struct {
	ResourceID   string `json:"resourceId"`
	Name         string `json:"name,omitempty"`
	OK           bool   `json:"ok"`
	DeploymentID string `json:"deploymentId,omitempty" doc:"redeploy: the new deployment."`
	Code         string `json:"code,omitempty" doc:"Why it failed: not_running, not_deployable, not_found, forbidden, restarting, …"`
	Message      string `json:"message,omitempty" doc:"What happened and how to fix it."`
}

// BulkOut answers a bulk action.
type BulkOut struct {
	Action    string         `json:"action"`
	Results   []BulkResult   `json:"results"`
	Succeeded int            `json:"succeeded"`
	Failed    int            `json:"failed"`
	Changeset *ChangesetView `json:"changeset,omitempty" doc:"delete: your draft with the removals staged."`
}

func (s *Server) registerBulk() {
	type bulkIn struct {
		ID   string `path:"id" doc:"Environment id."`
		Body struct {
			Action      string   `json:"action" enum:"redeploy,restart,stop,delete" doc:"redeploy and restart need the deployer role; stop and delete the editor role."`
			ResourceIDs []string `json:"resourceIds" minItems:"1" doc:"The resources to act on, in this environment."`
			Confirm     bool     `json:"confirm,omitempty" doc:"Required for stop and delete."`

			NoCache bool `json:"noCache,omitempty" doc:"redeploy: build without what is in the build cache (see redeploy-resource). A service where nothing is built is refused with no_build."`

			RemoveDependencies bool `json:"removeDependencies,omitempty" doc:"delete: also drop each deleted resource from the dependsOn of resources outside the set that wait for it (see stage-change). Without it those deletes fail with has_dependents."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "bulk-resources", Method: http.MethodPost, Path: "/v1/environments/{id}/bulk", Tags: []string{"Deployments"},
		Summary: "Act on several resources at once",
		Description: "Runs one action on each resource and reports each result; one failure does not stop the rest. " +
			"redeploy deploys each resource's current revision again; restart restarts running deployments; stop takes running deployments down " +
			"(the resource stays: redeploy brings it back); delete stages the removals in your draft, to review and apply like any change; one that was never deployed leaves your draft at once, and the changeset has no change for it. " +
			"Deletes run dependents first, so a set whose members wait for each other stages cleanly. " +
			"stop and delete need confirm=true (428 without). At most api.bulk.max_resources per call."},
		func(ctx context.Context, in *bulkIn) (*struct{ Body BulkOut }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			act := in.Body.Action
			ids := bulkDedupe(in.Body.ResourceIDs)
			if n := setBulkMax.Get(s.cfg, config.Instance); len(ids) > n {
				return nil, problem(http.StatusBadRequest, "too_many", "Too many resources",
					fmt.Sprintf("%d resources were sent; api.bulk.max_resources allows %d per call. Split the action into smaller batches.", len(ids), n))
			}
			if (act == "stop" || act == "delete") && !in.Body.Confirm {
				return nil, confirmRequired(fmt.Sprintf("%s %d resource(s)", strings.ToUpper(act[:1])+act[1:], len(ids)), `"confirm": true`)
			}
			need := authz.Deploy
			if act == "stop" || act == "delete" {
				need = authz.Edit
			}
			e, pr, err := s.Authz.Env(ctx, p, need, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			head, err := s.st.GetRevision(ctx, e.ID, 0)
			if err != nil {
				return nil, s.fail(err)
			}
			known := maps.Clone(head.Document.Resources)
			if act == "delete" {
				doc, err := s.draftOrHead(ctx, p, e)
				if err != nil {
					return nil, s.fail(err)
				}
				ids = dependentsFirst(doc, ids)
				if known == nil {
					known = map[string]*domain.Resource{}
				}
				maps.Copy(known, doc.Resources) // and what was never deployed: it is in the draft only
			}
			out := BulkOut{Action: act, Results: make([]BulkResult, 0, len(ids))}
			for _, id := range ids {
				res := BulkResult{ResourceID: id}
				r := known[id]
				if r == nil {
					res.Code, res.Message = "not_found", "Not in this environment's current revision."
				} else {
					res.Name = r.Name
					var err error
					switch act {
					case "redeploy":
						res.DeploymentID, err = s.bulkRedeploy(ctx, e, head, id, r, in.Body.NoCache)
					case "restart":
						err = s.bulkRestart(ctx, p, e, id, r)
					case "stop":
						err = s.bulkStop(ctx, p, e, id, r)
					case "delete":
						ch := &changeIn{ID: e.ID}
						ch.Body.Op, ch.Body.ResourceID, ch.Body.RemoveDependencies = "delete", id, in.Body.RemoveDependencies
						var cs *ChangesetView
						if cs, err = s.stage(ctx, p, e, ch); err == nil {
							out.Changeset = cs // a later one that fails takes nothing from the answer
						}
					}
					if err != nil {
						res.Code, res.Message = bulkErr(s.fail(err))
					} else {
						res.OK = true
					}
				}
				if res.OK {
					out.Succeeded++
				} else {
					out.Failed++
				}
				out.Results = append(out.Results, res)
			}
			if act == "stop" && out.Succeeded > 0 {
				s.auditAccess(ctx, "resources.stop", "", fmt.Sprintf("%d resources", out.Succeeded), pr.ID, map[string]any{"environmentId": e.ID, "results": out.Results})
			}
			return &struct{ Body BulkOut }{out}, nil
		})
}

func bulkDedupe(ids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func bulkErr(err error) (string, string) {
	var pr *Problem
	if errors.As(err, &pr) {
		return pr.Code, strings.TrimSpace(pr.Title + ". " + pr.Detail)
	}
	return "error", err.Error()
}

func (s *Server) bulkRedeploy(ctx context.Context, e *domain.Environment, head *domain.Revision, id string, r *domain.Resource, noCache bool) (string, error) {
	if !deployable(r.Kind) {
		return "", problem(http.StatusConflict, "not_deployable", "Not deployed", fmt.Sprintf("A %s has nothing to redeploy.", r.Kind))
	}
	if err := s.noCacheFits(r, noCache); err != nil {
		return "", err
	}
	var d *domain.Deployment
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		err := s.haBusy(ctx, tx, r, id, false) // D360
		if err != nil {
			return err
		}
		d, err = s.deployRequest(ctx, tx, deploy.Request{Env: e, Doc: head.Document, Revision: head.Number, Resource: id, Title: "Redeploy", NoCache: noCache})
		return err
	})
	if err != nil {
		return "", err
	}
	return d.ID, nil
}

func (s *Server) bulkRestart(ctx context.Context, p *auth.Principal, e *domain.Environment, id string, r *domain.Resource) error {
	if err := s.haBusy(ctx, s.st, r, id, false); err != nil { // D360
		return err
	}
	serving, err := s.st.ServingDeployments(ctx, e.ID)
	if err != nil {
		return err
	}
	d := serving[id]
	if d == nil || d.State != domain.DeployActive {
		return problem(http.StatusConflict, "not_running", "Not running", "Only a running deployment can be restarted. Redeploy it instead.")
	}
	if s.deploy.Restarting(id) {
		return problem(http.StatusConflict, "restarting", "Already restarting", "It is restarting now.")
	}
	s.logs.append(id, d.ID, "system", "Restart requested by "+p.User.Name+" (bulk)")
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		if err := s.deploy.Restart(ctx, tx, d); err != nil {
			return err
		}
		st, err := s.statusEvent(ctx, tx, e.ID, id)
		if err != nil {
			return err
		}
		return tx.Emit(st)
	})
	if err != nil {
		s.deploy.NotRestarted(id)
	}
	return err
}

func (s *Server) bulkStop(ctx context.Context, p *auth.Principal, e *domain.Environment, id string, r *domain.Resource) error {
	if !deployable(r.Kind) {
		return problem(http.StatusConflict, "not_deployable", "Nothing to stop", fmt.Sprintf("A %s does not run.", r.Kind))
	}
	if err := s.haBusy(ctx, s.st, r, id, true); err != nil { // D360
		return err
	}
	serving, err := s.st.ServingDeployments(ctx, e.ID)
	if err != nil {
		return err
	}
	if serving[id] == nil {
		if old, err := s.deploy.OldRun(ctx, e.ID, id); err != nil { // D434
			return err
		} else if !old {
			return problem(http.StatusConflict, "not_running", "Not running", "It has no running deployment to stop.")
		}
	}
	if r.Kind == domain.KindVM { // off, and started again with Start (deploy/vm_seam.go)
		if _, err := s.deploy.StopVM(ctx, e.ID, id, p.User.Name, false, nil); err != nil {
			return vmProblem(err, "Could not stop it")
		}
		return nil
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		if err := s.travelling(ctx, tx, e.ID, id); err != nil { // D379
			return err
		}
		if err := s.deploy.Teardown(ctx, tx, e.ID, id); err != nil {
			return err
		}
		st, err := s.statusEvent(ctx, tx, e.ID, id)
		if err != nil {
			return err
		}
		return tx.Emit(st)
	})
}
