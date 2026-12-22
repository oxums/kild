package api

// Coding workspaces and headless coding tasks (core/coding, D107): an agent
// edits a repository in a sandbox and opens a pull request through the
// source provider; the pull request's preview environment deploys through
// the previews flow. Live: coding.task.updated, coding.task.deleted and
// (streamed text, tool calls) coding.task.event on env.<id>.

import (
	"context"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/previews"
)

// CodingTaskList is an environment's coding tasks.
type CodingTaskList struct {
	Items []*coding.CodingTask `json:"items"`
}

// CodingTaskView is a task with its transcript and its preview environment.
type CodingTaskView struct {
	Task               *coding.CodingTask `json:"task"`
	Events             []ai.LoopEvent     `json:"events"`
	PreviewEnvironment string             `json:"previewEnvironmentId,omitempty" doc:"The preview environment of its pull request, once the forge's webhook created it."`
	PreviewState       string             `json:"previewState,omitempty"`
}

func codingEnv(e *domain.Environment, pr *domain.Project) coding.Env {
	return coding.Env{ID: e.ID, ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID}
}

// codingAccess loads a task and checks act on its environment.
func (s *Server) codingAccess(ctx context.Context, p *auth.Principal, act authz.Action, id string) (*coding.CodingTask, []ai.LoopEvent, coding.Env, error) {
	t, evs, err := s.aiState().coding.Get(ctx, id)
	if err != nil {
		return nil, nil, coding.Env{}, err
	}
	e, pr, err := s.Authz.Env(ctx, p, act, t.EnvironmentID)
	if err != nil {
		return nil, nil, coding.Env{}, err
	}
	return t, evs, codingEnv(e, pr), nil
}

func (s *Server) registerCoding() {
	c := s.aiState().coding
	tags := []string{"Coding"}
	type taskOut struct{ Body *coding.CodingTask }

	huma.Register(s.api, huma.Operation{OperationID: "list-coding-tasks", Method: http.MethodGet, Path: "/v1/environments/{id}/coding-tasks", Tags: tags,
		Summary: "List coding tasks", Description: "Newest first. Live: coding.task.updated and coding.task.deleted on env.<id>."},
		func(ctx context.Context, in *idPath) (*struct{ Body CodingTaskList }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			items, err := c.List(ctx, e.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body CodingTaskList }{CodingTaskList{Items: items}}, nil
		})

	type createIn struct {
		ID   string `path:"id"`
		Body coding.NewTask
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-coding-task", Method: http.MethodPost, Path: "/v1/environments/{id}/coding-tasks", Tags: tags,
		DefaultStatus: http.StatusCreated, Summary: "Start a coding task",
		Description: "Starts a sandbox (coding.image) in this environment, checks the repository out with a short-lived read-only credential and runs the agent. " +
			"headless: it works unattended and opens a pull request through the source provider (nothing is pushed from the sandbox); the pull request's preview environment " +
			"then deploys as usual. Otherwise it is a workspace: send messages, then propose. Needs the editor role."},
		func(ctx context.Context, in *createIn) (*taskOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := c.Submit(ctx, codingEnv(e, pr), p.User.ID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "coding.task.create", t.ID, t.Title, pr.ID, map[string]any{"environmentId": e.ID, "repository": t.Repository, "headless": t.Headless, "kind": "coding"})
			return &taskOut{t}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-coding-task", Method: http.MethodGet, Path: "/v1/coding-tasks/{id}", Tags: tags,
		Summary: "Get a coding task", Description: "With its transcript (coding.events.max most recent events) and, once the forge reported the pull request, its preview environment."},
		func(ctx context.Context, in *idPath) (*struct{ Body CodingTaskView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, evs, _, err := s.codingAccess(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v := CodingTaskView{Task: t, Events: evs}
			if v.Events == nil {
				v.Events = []ai.LoopEvent{}
			}
			if t.PR != nil {
				if list, err := previews.List(ctx, s.st, t.ProjectID); err == nil {
					for _, pv := range list {
						if pv.Number == int(t.PR.Number) && strings.EqualFold(pv.Repository, t.Repository) {
							v.PreviewEnvironment, v.PreviewState = pv.EnvironmentID, pv.State
						}
					}
				}
			}
			return &struct{ Body CodingTaskView }{v}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "cancel-coding-task", Method: http.MethodPost, Path: "/v1/coding-tasks/{id}/cancel", Tags: tags,
		Summary: "Cancel a coding task", Description: "Stops the agent. Its sandbox stays (coding.sandbox.after) so you can look around; delete the task to remove it."},
		func(ctx context.Context, in *idPath) (*taskOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.codingAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			t, err := c.Cancel(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &taskOut{t}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "delete-coding-task", Method: http.MethodDelete, Path: "/v1/coding-tasks/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Delete a coding task", Description: "Stops it and deletes its sandbox and transcript for good. An opened pull request stays open on the forge."},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, _, env, err := s.codingAccess(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := c.Delete(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "coding.task.delete", t.ID, t.Title, env.ProjectID, map[string]any{"environmentId": env.ID, "kind": "coding"})
			return nil, nil
		})

	type releaseCodingIn struct {
		ID   string `path:"id"`
		Body struct {
			Digest string `json:"digest" minLength:"1" doc:"hold.digest of the change you read."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "release-coding-task", Method: http.MethodPost, Path: "/v1/coding-tasks/{id}/release", Tags: tags,
		Summary: "Open the pull request of a change that waits for a person",
		Description: "For tasks in state held: an automation changed files that need a click (coding.protected_paths), or its budget ended before it was done. Read hold.files first and send hold.digest back, " +
			"so what opens is what you read; if the files changed since, the task waits again with the new ones. Cancel the task to drop the change."},
		func(ctx context.Context, in *releaseCodingIn) (*taskOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			_, _, env, err := s.codingAccess(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := c.Release(ctx, env, in.ID, in.Body.Digest)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "coding.task.release", t.ID, t.Title, env.ProjectID, map[string]any{"environmentId": env.ID, "kind": "coding", "digest": in.Body.Digest})
			return &taskOut{t}, nil
		})

	type msgIn struct {
		ID   string `path:"id"`
		Body struct {
			Text string `json:"text" minLength:"1" maxLength:"20000"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "send-coding-message", Method: http.MethodPost, Path: "/v1/coding-tasks/{id}/messages", Tags: tags,
		Summary: "Talk to a coding workspace", Description: "The agent continues with this message; follow coding.task.event for its answer. Only when the workspace is idle."},
		func(ctx context.Context, in *msgIn) (*taskOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			_, _, env, err := s.codingAccess(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := c.Send(ctx, env, in.ID, in.Body.Text)
			if err != nil {
				return nil, s.fail(err)
			}
			return &taskOut{t}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "propose-coding-task", Method: http.MethodPost, Path: "/v1/coding-tasks/{id}/propose", Tags: tags,
		Summary: "Open the pull request of a workspace", Description: "Commits the files the agent changed on the task's branch and opens a pull request through the source provider."},
		func(ctx context.Context, in *idPath) (*taskOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			_, _, env, err := s.codingAccess(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := c.Propose(ctx, env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "coding.task.propose", t.ID, t.Title, env.ProjectID, map[string]any{"environmentId": env.ID, "kind": "coding"})
			return &taskOut{t}, nil
		})
}
