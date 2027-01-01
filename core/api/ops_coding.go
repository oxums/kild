package api

// Coding workspaces and headless coding tasks (core/coding, D107): an agent
// edits a repository in a sandbox and opens a pull request through the
// source provider; the pull request's preview environment deploys through
// the previews flow. Live: coding.task.updated, coding.task.deleted,
// coding.task.queue (messages that a workspace's agent has not read),
// coding.access.asked and .answered (hosts that a sandbox asks for, D386) and
// (streamed text, tool calls) coding.task.event on env.<id>.

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/store"
)

// CodingTaskList is an environment's coding tasks.
type CodingTaskList struct {
	Items []*coding.CodingTask `json:"items"`
}

// CodingTaskView is a task with its transcript and its preview environment.
type CodingTaskView struct {
	Task               *coding.CodingTask     `json:"task"`
	Events             []ai.LoopEvent         `json:"events"`
	Queue              []coding.QueuedMessage `json:"queue" nullable:"false" doc:"Messages that the agent of a workspace has not read yet, in the order they were said. It reads all of them at its next step."`
	Access             CodingAccess           `json:"access" doc:"Hosts that its sandbox asked for."`
	PreviewEnvironment string                 `json:"previewEnvironmentId,omitempty" doc:"The preview environment of its pull request, once the forge's webhook created it."`
	PreviewState       string                 `json:"previewState,omitempty"`
}

// CodingAccess are the hosts that a coding task asked for.
type CodingAccess struct {
	Items     []coding.AccessAsk `json:"items" nullable:"false" doc:"In the order they were asked for."`
	MayAnswer bool               `json:"mayAnswer" doc:"Whether you may allow or deny a host for the task (editor)."`
	MayAlways bool               `json:"mayAlways" doc:"Whether you may allow a host for the project (always): whoever may change coding.egress.allow there. The project then has a copy of the whole list."`
}

// codingAsks lists what a task asked for, as the caller sees it.
func (s *Server) codingAsks(ctx context.Context, p *auth.Principal, id string, env coding.Env) (CodingAccess, error) {
	items, err := s.aiState().coding.Access(ctx, id)
	if err != nil {
		return CodingAccess{}, err
	}
	_, _, _, no := s.settingTarget(ctx, config.ScopeProject, coding.SetEgressAllow.Key, env.ProjectID)
	return CodingAccess{Items: items, MayAnswer: s.can(ctx, p, authz.Edit, env.ID), MayAlways: no == nil}, nil
}

// alwaysReach puts host on the project's list of what coding sandboxes reach.
func (s *Server) alwaysReach(ctx context.Context, env coding.Env, ref config.Ref, host, by string) error {
	st := s.aiState()
	st.listed.Lock()
	defer st.listed.Unlock()
	key := coding.SetEgressAllow.Key
	list, ok := s.cfg.Resolve(key, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: env.WorkspaceID}, ref}).Value.([]any)
	if !ok {
		return fmt.Errorf("%w: %s is not a list of host names. Put it right in Settings → Coding", store.ErrInvalid, key)
	}
	if slices.Contains(list, any(host)) {
		return nil
	}
	if err := s.changeSetting(ctx, ref, key, append(slices.Clone(list), host), by); err != nil {
		return err
	}
	s.settingSaved(ctx, ref, key, "setting.changed")
	return nil
}

// kildsName reports a name that leads to this Kild or to an app it publishes under its own domain: no coding sandbox
// may ask for one.
func (s *Server) kildsName(host string) bool {
	if s.ownHost(host) {
		return true
	}
	if base := strings.ToLower(strings.Trim(strings.TrimSpace(config.UIDomainsBase.Get(s.cfg, config.Instance)), ".")); base != "" && (host == base || strings.HasSuffix(host, "."+base)) {
		return true
	}
	for _, key := range []string{"server.public_url", setPublicURL.Key, dataapi.SetPublicURL.Key} {
		if v, ok := s.cfg.Resolve(key, config.Instance).Value.(string); ok && v != "" {
			if u, err := url.Parse(v); err == nil && strings.EqualFold(u.Hostname(), host) {
				return true
			}
		}
	}
	return false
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
		Description: "Starts a sandbox (coding.image) in this environment, checks the repository out and runs the agent: fx when the image has it, else Kild's own (coding.agent). " +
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
			env := codingEnv(e, pr)
			may := func(source string) error { return s.Teams().MayUseSource(ctx, p, source, pr) }
			if in.Body.Source, in.Body.Repository, err = c.Pick(ctx, env, in.Body.Source, in.Body.Repository, may); err != nil {
				return nil, s.fail(err)
			}
			t, err := c.Submit(ctx, env, p.User.ID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "coding.task.create", t.ID, t.Title, pr.ID, map[string]any{"environmentId": e.ID, "repository": t.Repository, "headless": t.Headless, "kind": "coding"})
			return &taskOut{t}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-coding-task", Method: http.MethodGet, Path: "/v1/coding-tasks/{id}", Tags: tags,
		Summary: "Get a coding task", Description: "With its transcript (up to coding.events.max events; of a longer one the oldest tool calls are gone first) and, once the forge reported the pull request, its preview environment."},
		func(ctx context.Context, in *idPath) (*struct{ Body CodingTaskView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, evs, env, err := s.codingAccess(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v := CodingTaskView{Task: t, Events: evs, Queue: []coding.QueuedMessage{}}
			if v.Access, err = s.codingAsks(ctx, p, t.ID, env); err != nil {
				return nil, s.fail(err)
			}
			if !t.Headless {
				if v.Queue, err = c.Queue(ctx, t.ID); err != nil {
					return nil, s.fail(err)
				}
			}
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
		Summary: "Cancel a coding task", Description: "Ends the task for good. Its sandbox stays (coding.sandbox.after) so you can look around; delete the task to remove it. To stop only what a workspace's agent does now, stop it."},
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
			Text string `json:"text,omitempty" maxLength:"20000" doc:"May be missing only with now: the agent then reads what waits already."`
			Now  bool   `json:"now,omitempty" doc:"While the agent works: stop what it does, so that it reads this and all that waits at once, instead of at its next step."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "send-coding-message", Method: http.MethodPost, Path: "/v1/coding-tasks/{id}/messages", Tags: tags,
		Summary: "Talk to a coding workspace", Description: "An idle workspace answers at once; follow coding.task.event on env.<id>. An agent at work is steered by it: it reads the message at its next step, after the tools that run now, and goes on. " +
			"Until then the message waits in queue (up to coding.queue.max; live as coding.task.queue), and it can be removed. After an answer that was stopped or failed, what was not read waits until you send something."},
		func(ctx context.Context, in *msgIn) (*taskOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			_, _, env, err := s.codingAccess(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := c.Send(ctx, env, in.ID, in.Body.Text, in.Body.Now)
			if err != nil {
				return nil, s.fail(err)
			}
			return &taskOut{t}, nil
		})

	type dropMsgIn struct {
		ID        string `path:"id"`
		MessageID string `path:"messageId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "drop-coding-message", Method: http.MethodDelete, Path: "/v1/coding-tasks/{id}/messages/{messageId}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Take a message back", Description: "Takes a message of a workspace's queue back before the agent reads it. 404 when it has read it already."},
		func(ctx context.Context, in *dropMsgIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.codingAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			if err := c.DropMessage(ctx, in.ID, in.MessageID); err != nil {
				return nil, s.fail(err)
			}
			return nil, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "stop-coding-task", Method: http.MethodPost, Path: "/v1/coding-tasks/{id}/stop", Tags: tags,
		Summary: "Stop what a workspace's agent does now", Description: "The workspace goes on: its files stay as they are, and it waits for the next message (state idle, a few seconds later at most: coding.fx.stop_grace). " +
			"So do the messages in queue. Cancel ends a task for good; a headless task has nothing to go on with, so it can only be cancelled."},
		func(ctx context.Context, in *idPath) (*taskOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.codingAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			t, err := c.StopAnswer(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &taskOut{t}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-coding-access", Method: http.MethodGet, Path: "/v1/coding-tasks/{id}/access", Tags: tags,
		Summary: "List the hosts a coding task asked for", Description: "A limited sandbox (coding.egress.enforce) reaches the hosts in coding.egress.allow. For another one its task asks, and waits (state asking) until somebody answers. " +
			"With coding.access.mode set to model, a model looks first (checking) and leaves to a person what it does not allow. " +
			"Live: coding.access.asked and coding.access.answered on env.<id>, each with all of the task's questions."},
		func(ctx context.Context, in *idPath) (*struct{ Body CodingAccess }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, _, env, err := s.codingAccess(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.codingAsks(ctx, p, t.ID, env)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body CodingAccess }{v}, nil
		})

	type answerAccessIn struct {
		ID    string `path:"id"`
		AskID string `path:"askId"`
		Body  struct {
			Answer string `json:"answer" enum:"allow,deny,always,revoke" doc:"allow: this one host, for this task. always: for every coding task of the project, by adding it to the project's coding.egress.allow. revoke: takes back what was allowed for this task."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "answer-coding-access", Method: http.MethodPost, Path: "/v1/coding-tasks/{id}/access/{askId}", Tags: tags,
		Summary: "Allow or deny a host", Description: "The sandbox reaches an allowed host at once, by any path and only at public addresses, and the agent goes on by itself. The first answer counts: 409 says who gave it. " +
			"A deny also counts when a model allowed it a moment before. revoke closes an allowed host again, also for connections that are open. " +
			"allow, deny and revoke need the editor role. always needs the right to change coding.egress.allow of the project."},
		func(ctx context.Context, in *answerAccessIn) (*struct{ Body *coding.AccessAsk }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, _, env, err := s.codingAccess(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var ref config.Ref
			if in.Body.Answer == coding.AnswerAlways {
				if _, ref, _, err = s.settingTarget(ctx, config.ScopeProject, coding.SetEgressAllow.Key, env.ProjectID); err != nil {
					return nil, s.fail(err)
				}
			}
			a, err := c.AnswerAccess(ctx, env, in.ID, in.AskID, in.Body.Answer, coding.Answerer{ID: p.User.ID, Name: cmp.Or(p.User.Name, p.User.Email)}, func(host string) error {
				return s.alwaysReach(ctx, env, ref, host, p.User.ID)
			})
			if a != nil { // also when the project's list did not change: the task has it
				did := in.Body.Answer
				switch {
				case a.TakenBack:
					did = coding.AnswerRevoke
				case did == coding.AnswerAlways && !a.Always:
					did = coding.AnswerAllow
				}
				s.auditAccess(ctx, "coding.access."+did, t.ID, t.Title, env.ProjectID, a.Audit(env.ID))
			}
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *coding.AccessAsk }{a}, nil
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
