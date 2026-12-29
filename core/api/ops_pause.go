package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Pause and resume (D128): stop a running service or function by hand until
// someone resumes it. Unlike sleep, nothing wakes it on a request.
func (s *Server) registerPause() {
	tags := []string{"Deployments"}
	huma.Register(s.api, huma.Operation{OperationID: "pause-resource", Method: http.MethodPost, Path: "/v1/resources/{id}/pause", Tags: tags,
		Summary: "Pause a running service or function",
		Description: "Its routes keep their domains and answer the Paused page (503), then its replicas stop; an isolate function leaves its runner. " +
			"Nothing wakes it on a request: only resume does. A cron service's runs, a function's schedules (skipped) and queue consumers (messages wait) are held. " +
			"A new deploy while paused builds but does not start. Survives a restart. Audited as deployment.paused."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body DeploymentView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.haBusy(ctx, s.st, r, in.ID, true); err != nil { // D360
				return nil, s.fail(err)
			}
			d, err := s.deploy.PauseResource(ctx, e.ID, in.ID, p.User.Name, func(tx store.Tx, d *domain.Deployment) error {
				return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "deployment.paused", TargetKind: "resource", TargetID: in.ID, TargetName: r.Name,
					WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]string{"deployment": d.ID, "environment": e.ID}})
			})
			if err != nil {
				return nil, s.fail(pauseProblem(err, "pause_failed", "Could not pause it"))
			}
			return &struct{ Body DeploymentView }{deploymentView(d)}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "resume-resource", Method: http.MethodPost, Path: "/v1/resources/{id}/resume", Tags: tags,
		Summary: "Resume a paused service or function",
		Description: "Starts its paused deployment again as a deploy does (a deployment that never ran runs its pre-deploy command first), and answers once it serves " +
			"(up to deploy.pause.resume_timeout; past it a 409 resuming, while the start goes on). Audited as deployment.resumed."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body DeploymentView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deploy.ResumeResource(ctx, e.ID, in.ID, func(tx store.Tx, d *domain.Deployment) error {
				if err := s.upgrading(ctx, tx, e.ID, in.ID, r.Name); err != nil { // D364
					return err
				}
				if err := s.haBusy(ctx, tx, r, in.ID, false); err != nil { // D360
					return err
				}
				return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "deployment.resumed", TargetKind: "resource", TargetID: in.ID, TargetName: r.Name,
					WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]string{"deployment": d.ID, "environment": e.ID}})
			})
			if err != nil {
				return nil, s.fail(pauseProblem(err, "resume_failed", "Could not resume it"))
			}
			return &struct{ Body DeploymentView }{deploymentView(d)}, nil
		})
}

// pauseProblem explains a pause or resume that did not happen.
func pauseProblem(err error, code, title string) error {
	sentence := func(s string) string { s = strings.TrimSuffix(s, "."); return strings.ToUpper(s[:1]) + s[1:] + "." }
	var own interface {
		Problem() (int, string, string, string)
	}
	switch {
	case errors.As(err, &own): // it says all of that itself
		return err
	case errors.Is(err, deploy.ErrStillStarting):
		return problem(http.StatusConflict, "resuming", "Still starting", sentence(strings.TrimPrefix(err.Error(), deploy.ErrStillStarting.Error()+": ")))
	case errors.Is(err, store.ErrConflict):
		return problem(http.StatusConflict, code, title, sentence(strings.TrimPrefix(err.Error(), store.ErrConflict.Error()+": ")))
	case errors.Is(err, deploy.ErrStartFailed):
		return problem(http.StatusConflict, code, title, sentence(err.Error())+" Open its deploy logs for the reason, fix it and deploy again.")
	}
	return err
}
