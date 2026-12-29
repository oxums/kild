package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/previews"
)

// PreviewView is a PR environment with its environment name and public URLs.
type PreviewView struct {
	previews.Preview
	Name     string         `json:"name" doc:"The preview environment's name."`
	BaseName string         `json:"baseName,omitempty" doc:"The base environment's name."`
	URLs     []previews.URL `json:"urls"`
	CanAct   bool           `json:"canAct" doc:"You may approve or remove it (deploy rights on the project)."`
}

// PreviewSettings is a project's PR environment settings, resolved (config entries previews.*).
type PreviewSettings struct {
	Enabled         bool   `json:"enabled"`
	BaseEnvironment string `json:"baseEnvironment"`
}

func (s *Server) registerPreviews() {
	s.previews = previews.New(previews.Options{Store: s.st, Config: s.cfg, Jobs: s.jobs, Log: s.log.With("area", "previews"), Deploy: s.deploy,
		Source: s.sourceClient, Dashboard: func() string { return setPublicURL.Get(s.cfg, config.Instance) },
		Branch:        s.branchPreview,                                   // database branching (ops_envs_branch.go)
		ApprovalCheck: s.previewApprovalCheck, Pending: s.previewPending, // approve from GitHub (ops_gates.go)
		Notify: func(ctx context.Context, n notify.Notification) { // s.p2.notify may be wired after routes
			if s.p2.notify == nil {
				return
			}
			if err := s.p2.notify.Send(ctx, n); err != nil {
				s.log.Warn("preview notification not sent", "event", n.Event, "err", err)
			}
		}})
	if s.builds != nil {
		s.builds.trigger.OnPullRequest(s.previews.Handle)
	}
	tags := []string{"Previews"}

	type listOut struct {
		Body struct {
			Previews []PreviewView   `json:"previews"`
			Settings PreviewSettings `json:"settings"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-previews", Method: http.MethodGet, Path: "/v1/projects/{id}/previews", Tags: tags,
		Summary: "A project's PR environments",
		Description: "Every preview with its pull request, state and URLs, plus the project's preview settings. Three queries however many previews. " +
			"Turn previews on with the config entry previews.enabled at project scope (PUT /v1/config/project/previews.enabled?id=<project id>). Live: preview.updated and preview.deleted on project.<id>."},
		func(ctx context.Context, in *idPath) (*listOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			proj, err := s.Authz.Project(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := previews.List(ctx, s.st, proj.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			envList, err := s.st.ListEnvironments(ctx, proj.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			names := map[string]string{}
			for _, e := range envList {
				names[e.ID] = e.Name
			}
			ids := make([]string, 0, len(list))
			for _, pv := range list {
				ids = append(ids, pv.EnvironmentID)
			}
			heads, err := s.st.HeadDocuments(ctx, ids)
			if err != nil {
				return nil, s.fail(err)
			}
			can, err := s.Authz.Can(ctx, p, authz.Deploy, authz.ProjectResource(proj))
			if err != nil {
				return nil, s.fail(err)
			}
			out := &listOut{}
			out.Body.Previews = []PreviewView{}
			for _, pv := range list {
				var doc *domain.Document
				if h := heads[pv.EnvironmentID]; h != nil {
					doc = h.Document
				}
				out.Body.Previews = append(out.Body.Previews, PreviewView{Preview: *pv, Name: names[pv.EnvironmentID], BaseName: names[pv.BaseEnvironmentID],
					URLs: previews.URLs(doc), CanAct: can})
			}
			chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: proj.WorkspaceID}, {Scope: config.ScopeProject, ID: proj.ID}}
			out.Body.Settings = PreviewSettings{Enabled: previews.SetEnabled.Get(s.cfg, chain), BaseEnvironment: previews.SetBase.Get(s.cfg, chain)}
			return out, nil
		})

	type approveIn struct {
		ID   string `path:"id"`
		Body struct {
			Commit string `json:"commit,omitempty" doc:"The head commit you reviewed. When set and the pull request moved on since, nothing is approved (409)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "approve-preview", Method: http.MethodPost, Path: "/v1/environments/{id}/preview/approve", Tags: tags,
		Summary: "Approve a fork pull request's preview (D15)",
		Description: "Builds and deploys the pull request's head commit without the base's secrets and without build cache (a bc/none instance must run). " +
			"Every new push to the fork needs a new approval. Needs deploy rights on the preview and its base environment."},
		func(ctx context.Context, in *approveIn) (*struct{ Body *previews.Preview }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Deploy, in.ID); err != nil {
				return nil, s.fail(err)
			}
			pv, err := previews.Get(ctx, s.st, in.ID)
			if err != nil {
				return nil, s.failPreview(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Deploy, pv.BaseEnvironmentID); err != nil {
				return nil, s.fail(err)
			}
			out, err := s.previews.Approve(ctx, in.ID, p.User.ID, in.Body.Commit)
			if err != nil {
				return nil, s.failPreview(err)
			}
			return &struct{ Body *previews.Preview }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "remove-preview", Method: http.MethodDelete, Path: "/v1/environments/{id}/preview", Tags: tags,
		Summary: "Remove a PR environment now", DefaultStatus: http.StatusAccepted,
		Description: "Stops its services at once and deletes the environment after previews.teardown.grace, as merging the pull request would. " +
			"A later push to the pull request creates it again. Needs `?confirm=<environment name>` and deploy rights on the project."},
		func(ctx context.Context, in *struct {
			ID      string `path:"id"`
			Confirm string `query:"confirm" doc:"The environment's exact name, to confirm removing it."`
		}) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, proj, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Deploy, authz.ProjectResource(proj)); err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != e.Name {
				return nil, confirmRequired(fmt.Sprintf("Removing preview “%s”", e.Name)+s.andRuns(ctx, e.ProjectID, e.ID), fmt.Sprintf("?confirm=%s (the environment name)", e.Name))
			}
			return nil, s.failPreview(s.previews.Close(ctx, e.ID, "Removed by hand"))
		})
}

func (s *Server) startPreviews(ctx context.Context) {
	if s.previews != nil {
		s.previews.Start(ctx)
	}
}

// failPreview maps previews errors to problems.
func (s *Server) failPreview(err error) error {
	var pp *previews.Problem
	switch {
	case err == nil:
		return nil
	case errors.Is(err, previews.ErrNotPreview):
		return problem(http.StatusNotFound, "not_preview", "Not a PR environment", "This environment was not created for a pull request, so it has no preview to approve or remove. Delete it from the environment menu instead.")
	case errors.As(err, &pp):
		return problem(pp.Status, pp.Code, pp.Title, pp.Detail)
	}
	return s.fail(err)
}

// previewPR is the pull request number of a preview environment, for deployments made by pushes ("" otherwise).
func (s *Server) previewPR(ctx context.Context, envID string) string {
	if s.previews == nil {
		return ""
	}
	return s.previews.PRNumber(ctx, envID)
}
