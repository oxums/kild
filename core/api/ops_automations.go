package api

// Automations (core/automations, D354): an event, a schedule or a signed
// incoming request starts a coding task that opens a pull request. Reading
// needs project Read; creating, changing, running and deleting need Edit, and
// Edit on the environment the automation works in. Live: automation.updated,
// automation.deleted and automation.run.updated on project.<id>.automations.

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/automations"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

func (s *Server) initAutomations() {
	s.automations = automations.New(automations.Options{Store: s.st, Config: s.cfg, Logger: s.log.With("area", "automations"),
		Tasks: s.aiState().coding, Authz: s.Authz, Notify: s.p2.notify, Map: s.p2.hooks.Map, MaySource: s.Teams().MayUseSource,
		Priced: s.aiState().ai.Priced, Redact: s.notifyRedactor,
		Logs: func(ctx context.Context, resourceID, deploymentID string, n int) []string {
			lines := s.logs.lines(ctx, resourceID, 0, n, &logFilter{deploymentID: deploymentID})
			out := make([]string, 0, len(lines))
			for _, l := range lines {
				out = append(out, l.Text)
			}
			return out
		}})
	s.aiState().coding.Origin = s.automations.Origin
}

// startAutomations runs after startAI, which marks the tasks a restart cut off.
func (s *Server) startAutomations(ctx context.Context) {
	s.wg.Go(func() { s.automations.Start(ctx) })
}

// AutomationList is a project's automations.
type AutomationList struct {
	Items []*automations.Automation `json:"items" nullable:"false"`
}

// AutomationRunList is one page of runs, newest first.
type AutomationRunList struct {
	Items []*automations.AutomationRun `json:"items" nullable:"false"`
	Next  string                       `json:"next,omitempty" doc:"Pass as after for the next page; absent on the last."`
}

// AutomationSaved is an automation someone just created or changed.
type AutomationSaved struct {
	Automation *automations.Automation        `json:"automation"`
	Secrets    []automations.AutomationSecret `json:"secrets" nullable:"false" doc:"Of the incoming addresses this made. Shown again with the secret operation."`
}

func automationTag(v int) string { return fmt.Sprintf("v%d", v) }

func (s *Server) registerAutomations() {
	s.initAutomations()
	m := s.automations
	tags := []string{"Automations"}

	automation := func(ctx context.Context, act authz.Action, id string) (*auth.Principal, *automations.Automation, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, nil, err
		}
		a, err := m.Get(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		if _, err := s.Authz.Project(ctx, p, act, a.ProjectID); err != nil {
			return nil, nil, err
		}
		if act != authz.Read { // and in the environment it works in, while that exists
			if _, _, err := s.Authz.Env(ctx, p, act, a.EnvironmentID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, nil, err
			}
		}
		return p, a, nil
	}
	run := func(ctx context.Context, act authz.Action, id string) (*automations.AutomationRun, error) {
		r, err := m.GetRun(ctx, id)
		if err != nil {
			if _, merr := me(ctx); merr != nil {
				return nil, merr
			}
			return nil, err
		}
		_, _, err = automation(ctx, act, r.AutomationID)
		return r, err
	}

	huma.Register(s.api, huma.Operation{OperationID: "list-automations", Method: http.MethodGet, Path: "/v1/projects/{id}/automations", Tags: tags,
		Summary: "A project's automations", Description: "Oldest first, each with its last runs, this month's cost and what did not run (one query). Live: automation.updated and automation.deleted on project.<id>.automations."},
		func(ctx context.Context, in *idPath) (*struct{ Body AutomationList }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			items, err := m.List(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body AutomationList }{AutomationList{Items: items}}, nil
		})

	type automationOptionsIn struct {
		ID          string `path:"id"`
		Environment string `query:"environment" doc:"Where the automation would work. Empty: the project's settings decide alone."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-automation-options", Method: http.MethodGet, Path: "/v1/projects/{id}/automations/options", Tags: tags,
		Summary: "What an automation can be made of here", Description: "Starting points, the events one can start on, and what is missing before one can run (a model provider, a price for its model, the project's switch)."},
		func(ctx context.Context, in *automationOptionsIn) (*struct {
			Body *automations.AutomationOptions
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct {
				Body *automations.AutomationOptions
			}{m.OptionsFor(ctx, pr, in.Environment)}, nil
		})

	type automationCreateIn struct {
		ID   string `path:"id"`
		Body automations.AutomationInput
	}
	type savedOut struct {
		ETag string `header:"ETag"`
		Body AutomationSaved
	}
	saved := func(a *automations.Automation, sec []automations.AutomationSecret) *savedOut {
		if sec == nil {
			sec = []automations.AutomationSecret{}
		}
		return &savedOut{ETag: etag(automationTag(a.Version)), Body: AutomationSaved{Automation: a, Secrets: sec}}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-automation", Method: http.MethodPost, Path: "/v1/projects/{id}/automations", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Add an automation",
		Description: "name, environmentId, triggers, prompt and workspace.repository are required. It runs as you, with your permissions at each start, and can do two things: read the repository in a sandbox, " +
			"and open pull requests in it. It is off unless enabled is true, which is refused while something it needs is missing. The answer carries the signing secret of each incoming address."},
		func(ctx context.Context, in *automationCreateIn) (*savedOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			a, sec, err := m.Create(ctx, p, in.ID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "automation.create", a.ID, a.Name, a.ProjectID, map[string]any{"kind": "automation", "repository": a.Workspace.Repository, "enabled": a.Enabled})
			return saved(a, sec), nil
		})

	type automationOut struct {
		ETag string `header:"ETag"`
		Body *automations.Automation
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-automation", Method: http.MethodGet, Path: "/v1/automations/{id}", Tags: tags,
		Summary: "One automation", Description: "Send the ETag back as If-Match when you change it."},
		func(ctx context.Context, in *idPath) (*automationOut, error) {
			_, a, err := automation(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &automationOut{ETag: etag(automationTag(a.Version)), Body: a}, nil
		})

	type automationUpdateIn struct {
		ID      string `path:"id"`
		IfMatch string `header:"If-Match" doc:"The ETag you read; the change is refused if someone changed the automation since."`
		Body    automations.AutomationInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-automation", Method: http.MethodPatch, Path: "/v1/automations/{id}", Tags: tags,
		Summary: "Change an automation, or turn it on or off",
		Description: "Only the fields you send change; triggers replaces the list (send a trigger's id back to keep it). Whoever changes what it does, or turns it on, is who it runs as from then on. " +
			"Changing it resets the count of what did not run."},
		func(ctx context.Context, in *automationUpdateIn) (*savedOut, error) {
			p, old, err := automation(ctx, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			a, sec, err := m.Update(ctx, p, in.ID, in.Body, func(v int) error { return ifMatch(in.IfMatch, automationTag(v)) })
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "automation.update", a.ID, a.Name, a.ProjectID, map[string]any{"kind": "automation", "enabled": a.Enabled, "runAsChanged": old.RunAs != a.RunAs})
			return saved(a, sec), nil
		})

	type automationDeleteIn struct {
		ID      string `path:"id"`
		Confirm string `query:"confirm" doc:"The automation's name, to confirm."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-automation", Method: http.MethodDelete, Path: "/v1/automations/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Delete an automation", Description: "Needs ?confirm=<the automation's name>. Deletes its runs too and stops one that is going; pull requests it opened stay open."},
		func(ctx context.Context, in *automationDeleteIn) (*empty, error) {
			_, a, err := automation(ctx, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != a.Name {
				return nil, confirmRequired(fmt.Sprintf("Deleting the automation “%s” and its runs", a.Name), fmt.Sprintf("?confirm=%s (the automation's name)", a.Name))
			}
			if err := m.Delete(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "automation.delete", a.ID, a.Name, a.ProjectID, map[string]any{"kind": "automation"})
			return nil, nil
		})

	type runOut struct{ Body *automations.AutomationRun }
	huma.Register(s.api, huma.Operation{OperationID: "run-automation", Method: http.MethodPost, Path: "/v1/automations/{id}/run", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Run an automation now",
		Description: "On the newest event of the project that would start it (none: without one). Works while the automation is off, so you can try it first. It counts towards the budget, and waits while another run is going. " +
			"The run's coding task (taskId) has the transcript, live as coding.task.event on env.<id>."},
		func(ctx context.Context, in *idPath) (*runOut, error) {
			p, a, err := automation(ctx, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			r, err := m.Run(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "automation.run", a.ID, a.Name, a.ProjectID, map[string]any{"kind": "automation", "run": r.ID})
			return &runOut{r}, nil
		})

	type automationRunsIn struct {
		ID    string `path:"id"`
		After string `query:"after" doc:"next of the page before."`
		Limit int    `query:"limit" minimum:"0" maximum:"1000"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-automation-runs", Method: http.MethodGet, Path: "/v1/automations/{id}/runs", Tags: tags,
		Summary: "An automation's runs", Description: "Newest first, kept for automations.history.keep. Live: automation.run.updated on project.<id>.automations."},
		func(ctx context.Context, in *automationRunsIn) (*struct{ Body AutomationRunList }, error) {
			if _, _, err := automation(ctx, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			items, next, err := m.Runs(ctx, in.ID, store.Page{After: in.After, Limit: store.Limit(s.cfg, store.Page{Limit: in.Limit})})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body AutomationRunList }{AutomationRunList{Items: items, Next: next}}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-automation-run", Method: http.MethodGet, Path: "/v1/automation-runs/{id}", Tags: tags,
		Summary: "One run", Description: "What started it, what it cost, its coding task and its pull request."},
		func(ctx context.Context, in *idPath) (*runOut, error) {
			r, err := run(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &runOut{r}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "cancel-automation-run", Method: http.MethodPost, Path: "/v1/automation-runs/{id}/cancel", Tags: tags,
		Summary: "Stop a run", Description: "Stops the agent, takes a waiting run off the queue, or drops the change of a run that waits for a person."},
		func(ctx context.Context, in *idPath) (*runOut, error) {
			if _, err := run(ctx, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			r, err := m.Cancel(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &runOut{r}, nil
		})

	type automationSecretIn struct {
		ID      string `path:"id"`
		Trigger string `path:"trigger" doc:"The incoming trigger's id."`
		Confirm bool   `query:"confirm" doc:"true, to confirm."`
		Rotate  bool   `query:"rotate" doc:"true: make a new secret. The old one stops working at once."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "automation-incoming-secret", Method: http.MethodPost, Path: "/v1/automations/{id}/incoming/{trigger}/secret", Tags: tags,
		Summary: "Show or replace the secret of an incoming address", Description: "Needs ?confirm=true: whoever has the secret can start the automation. rotate=true makes a new one."},
		func(ctx context.Context, in *automationSecretIn) (*struct {
			Body *automations.AutomationSecret
		}, error) {
			_, a, err := automation(ctx, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				what := "Showing the secret lets whoever sees it start this automation."
				if in.Rotate {
					what = "The old secret stops working at once, so senders that use it are refused until you give them the new one."
				}
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required", what+" Repeat the request with ?confirm=true to confirm.")
			}
			sec, err := m.Secret(ctx, in.ID, in.Trigger, in.Rotate)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "automation.secret", a.ID, a.Name, a.ProjectID, map[string]any{"kind": "automation", "trigger": in.Trigger, "rotated": in.Rotate})
			return &struct {
				Body *automations.AutomationSecret
			}{sec}, nil
		})

	type incomingIn struct {
		ID        string `path:"id"`
		Trigger   string `path:"trigger"`
		MsgID     string `header:"webhook-id" doc:"Unique per message, the same when you send it again. The same id starts nothing twice."`
		Timestamp string `header:"webhook-timestamp" doc:"Unix seconds, within automations.incoming.tolerance of the server's clock."`
		Signature string `header:"webhook-signature" doc:"v1,<base64 HMAC-SHA256 of id.timestamp.body>"`
		RawBody   []byte
	}
	huma.Register(s.api, huma.Operation{OperationID: "automation-incoming", Method: http.MethodPost, Path: "/v1/automations/{id}/incoming/{trigger}", Tags: tags, DefaultStatus: http.StatusAccepted,
		Security: []map[string][]string{}, MaxBodyBytes: 1<<20 + 1, // automations.event.max_bytes decides below that
		Summary: "Start an automation from outside",
		Description: "No sign-in: the request is signed as Standard Webhooks describes, with the address's secret (any Standard Webhooks library does it). " +
			"The body, JSON or text, goes to the agent as data, never as instructions. A forge's own message about a pull request from a fork (GitHub, Gitea, Forgejo, GitLab, Bitbucket) starts nothing."},
		func(ctx context.Context, in *incomingIn) (*struct {
			Body *automations.IncomingAnswer
		}, error) {
			if most := automations.SetEventBytes.Get(s.cfg, config.Instance); len(in.RawBody) > most {
				return nil, problem(http.StatusRequestEntityTooLarge, "too_large", "Request too large",
					fmt.Sprintf("The body has %d bytes; an incoming request may have %d (automations.event.max_bytes). Send less: an id or a link is enough.", len(in.RawBody), most))
			}
			h := http.Header{}
			h.Set("webhook-id", in.MsgID)
			h.Set("webhook-timestamp", in.Timestamp)
			h.Set("webhook-signature", in.Signature)
			out, err := m.Incoming(ctx, in.ID, in.Trigger, h, in.RawBody)
			if errors.Is(err, automations.ErrRefused) {
				return nil, problem(http.StatusUnauthorized, "bad_signature", "Request refused", automations.Sentence(err))
			}
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct {
				Body *automations.IncomingAnswer
			}{out}, nil
		})
}
