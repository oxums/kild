package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks"
)

// registerWebhooks: signed outgoing webhooks and their delivery log (core/webhooks).
// Reading needs project Read; sending tests, redelivering, pausing and
// resuming need Edit; creating, changing, deleting and secrets need Manage.
// Live updates: webhook.delivery.updated, webhook.endpoint.updated and
// webhook.endpoint.deleted on the project.<id> topic.
func (s *Server) registerWebhooks() {
	tags := []string{"Webhooks"}

	// webhook loads a webhook and checks act on its project.
	webhook := func(ctx context.Context, act authz.Action, id string) (*webhooks.Endpoint, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, err
		}
		e, err := s.p2.hooks.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if _, err := s.Authz.Project(ctx, p, act, e.ProjectID); err != nil {
			return nil, err
		}
		return e, nil
	}
	delivery := func(ctx context.Context, act authz.Action, id string) (*webhooks.WebhookDelivery, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, err
		}
		d, err := s.p2.hooks.Delivery(ctx, id)
		if err != nil {
			return nil, err
		}
		if _, err := s.Authz.Project(ctx, p, act, d.ProjectID); err != nil {
			return nil, err
		}
		return d, nil
	}
	project := func(ctx context.Context, act authz.Action, id string) error {
		p, err := me(ctx)
		if err != nil {
			return err
		}
		_, err = s.Authz.Project(ctx, p, act, id)
		return err
	}

	huma.Register(s.api, huma.Operation{OperationID: "list-webhook-event-types", Method: http.MethodGet, Path: "/v1/webhooks/event-types", Tags: tags,
		Summary: "Webhook event types",
		Description: "Every event type a webhook can subscribe to, grouped, with an example data object. Subscriptions also accept group globs " +
			"(deployment.*) and * for everything. Payloads follow Standard Webhooks: {\"type\", \"timestamp\", \"data\"}, signed in the " +
			"webhook-id, webhook-timestamp and webhook-signature headers."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body []webhooks.WebhookEventType }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []webhooks.WebhookEventType }{webhooks.Catalog()}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-webhooks", Method: http.MethodGet, Path: "/v1/projects/{id}/webhooks", Tags: tags,
		Summary: "A project's webhooks", Description: "With each one's recent delivery outcomes and success rate. One query."},
		func(ctx context.Context, in *idPath) (*struct{ Body []webhooks.Webhook }, error) {
			if err := project(ctx, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.p2.hooks.List(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []webhooks.Webhook }{list}, nil
		})

	// note writes down who changed a webhook or saw its secret.
	note := func(ctx context.Context, action, projectID, id, name string) {
		s.auditQuiet(ctx, audit.Entry{Action: "webhook." + action, TargetKind: "webhook", TargetID: id, TargetName: name, ProjectID: projectID})
	}

	type createIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body webhooks.WebhookInput
	}
	type withSecret struct {
		Webhook webhooks.Webhook `json:"webhook"`
		Secret  string           `json:"secret" doc:"The whsec_… signing secret. Verify deliveries with it (any Standard Webhooks library, or kild webhooks verify)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-webhook", Method: http.MethodPost, Path: "/v1/projects/{id}/webhooks", Tags: tags,
		Summary: "Add a webhook", DefaultStatus: http.StatusCreated,
		Description: "name, url and events are required. The answer carries the signing secret; reveal-secret shows it again later."},
		func(ctx context.Context, in *createIn) (*struct{ Body withSecret }, error) {
			if err := project(ctx, authz.Manage, in.ID); err != nil {
				return nil, s.fail(err)
			}
			v, secret, err := s.p2.hooks.Create(ctx, in.ID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			note(ctx, "created", in.ID, v.ID, v.Name)
			return &struct{ Body withSecret }{withSecret{*v, secret}}, nil
		})

	type viewOut struct {
		ETag string `header:"ETag"`
		Body webhooks.Webhook
	}
	view := func(e *webhooks.Endpoint) *viewOut {
		return &viewOut{ETag: etag(versionTag(e.UpdatedAt)), Body: e.View()}
	}
	viewOf := func(v *webhooks.Webhook) *viewOut { return &viewOut{ETag: etag(versionTag(v.UpdatedAt)), Body: *v} }

	huma.Register(s.api, huma.Operation{OperationID: "get-webhook", Method: http.MethodGet, Path: "/v1/webhooks/{id}", Tags: tags,
		Summary: "One webhook", Description: "Send the ETag back as If-Match when you change it."},
		func(ctx context.Context, in *idPath) (*viewOut, error) {
			e, err := webhook(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return view(e), nil
		})

	type updateIn struct {
		ID      string `path:"id"`
		IfMatch string `header:"If-Match" doc:"The ETag you read; the change is refused if the webhook changed since."`
		Body    webhooks.WebhookInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-webhook", Method: http.MethodPatch, Path: "/v1/webhooks/{id}", Tags: tags,
		Summary: "Change a webhook", Description: "Only the fields you send change. headers replaces the set; an empty value keeps that header's stored value."},
		func(ctx context.Context, in *updateIn) (*viewOut, error) {
			e, err := webhook(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := ifMatch(in.IfMatch, versionTag(e.UpdatedAt)); err != nil {
				return nil, err
			}
			v, err := s.p2.hooks.Update(ctx, in.ID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			note(ctx, "updated", v.ProjectID, v.ID, v.Name)
			return viewOf(v), nil
		})

	type deleteIn struct {
		ID      string `path:"id"`
		Confirm string `query:"confirm" doc:"The webhook's name, to confirm."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-webhook", Method: http.MethodDelete, Path: "/v1/webhooks/{id}", Tags: tags,
		Summary: "Delete a webhook", DefaultStatus: http.StatusNoContent,
		Description: "Needs ?confirm=<the webhook's name>. Its delivery log stays readable by delivery id until webhooks.log.retention."},
		func(ctx context.Context, in *deleteIn) (*struct{}, error) {
			e, err := webhook(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != e.Name {
				return nil, confirmRequired(fmt.Sprintf("Deleting webhook “%s”", e.Name), fmt.Sprintf("?confirm=%s (the webhook's name)", e.Name))
			}
			if err := s.p2.hooks.Delete(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			note(ctx, "deleted", e.ProjectID, e.ID, e.Name)
			return nil, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "rotate-webhook-secret", Method: http.MethodPost, Path: "/v1/webhooks/{id}/rotate-secret", Tags: tags,
		Summary:     "Rotate a webhook's signing secret",
		Description: "Returns the new secret. The previous one keeps signing too (a second signature) for webhooks.secret.rotation_overlap, so receivers can switch without dropping events."},
		func(ctx context.Context, in *idPath) (*struct{ Body withSecret }, error) {
			if _, err := webhook(ctx, authz.Manage, in.ID); err != nil {
				return nil, s.fail(err)
			}
			v, secret, err := s.p2.hooks.RotateSecret(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			note(ctx, "secret_rotated", v.ProjectID, v.ID, v.Name)
			return &struct{ Body withSecret }{withSecret{*v, secret}}, nil
		})

	type revealIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm" doc:"true, to confirm that the secret should be shown."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "reveal-webhook-secret", Method: http.MethodPost, Path: "/v1/webhooks/{id}/reveal-secret", Tags: tags,
		Summary: "Show a webhook's signing secret", Description: "Needs ?confirm=true. Also shows the previous secret while it still signs after a rotation."},
		func(ctx context.Context, in *revealIn) (*struct{ Body webhooks.WebhookSecrets }, error) {
			e, err := webhook(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
					"Showing a signing secret lets whoever sees it forge deliveries. Repeat the request with ?confirm=true to confirm.")
			}
			sec, err := s.p2.hooks.RevealSecret(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			note(ctx, "secret_revealed", e.ProjectID, e.ID, e.Name)
			return &struct{ Body webhooks.WebhookSecrets }{*sec}, nil
		})

	type pauseIn struct {
		ID   string `path:"id"`
		Body struct {
			Reason string `json:"reason,omitempty" maxLength:"500" doc:"Shown on the webhook."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "pause-webhook", Method: http.MethodPost, Path: "/v1/webhooks/{id}/pause", Tags: tags,
		Summary: "Pause a webhook", Description: "No new deliveries are made and scheduled retries fail as paused. Resume, then resend failed, to catch up."},
		func(ctx context.Context, in *pauseIn) (*viewOut, error) {
			if _, err := webhook(ctx, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.p2.hooks.Pause(ctx, in.ID, in.Body.Reason)
			if err != nil {
				return nil, s.fail(err)
			}
			return viewOf(v), nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "resume-webhook", Method: http.MethodPost, Path: "/v1/webhooks/{id}/resume", Tags: tags,
		Summary: "Resume a paused webhook", Description: "Also clears its failure streak."},
		func(ctx context.Context, in *idPath) (*viewOut, error) {
			if _, err := webhook(ctx, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.p2.hooks.Resume(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return viewOf(v), nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "test-webhook", Method: http.MethodPost, Path: "/v1/webhooks/{id}/test", Tags: tags,
		Summary:     "Send a test event",
		Description: "Sends a webhook.test event now (even to a paused webhook) and answers with the delivery and the attempt's result. Tests are never retried."},
		func(ctx context.Context, in *idPath) (*struct{ Body webhooks.WebhookDelivery }, error) {
			if _, err := webhook(ctx, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			d, err := s.p2.hooks.SendTest(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body webhooks.WebhookDelivery }{d.Public()}, nil
		})

	type resendIn struct {
		ID   string `path:"id"`
		Body struct {
			Since time.Time `json:"since" doc:"Resend failed deliveries created at or after this time."`
		}
	}
	type resendOut struct {
		Body struct {
			Queued int `json:"queued" doc:"How many deliveries got a fresh retry schedule (at most webhooks.resend.max)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "resend-failed-webhook-deliveries", Method: http.MethodPost, Path: "/v1/webhooks/{id}/resend-failed", Tags: tags,
		Summary: "Resend failed deliveries", Description: "Every failed delivery since a time gets a fresh retry schedule, starting now, with its original webhook-id."},
		func(ctx context.Context, in *resendIn) (*resendOut, error) {
			if _, err := webhook(ctx, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			n, err := s.p2.hooks.ResendFailed(ctx, in.ID, in.Body.Since)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &resendOut{}
			out.Body.Queued = n
			return out, nil
		})

	type DeliveriesQuery struct {
		PageQuery
		Status    string `query:"status" enum:"pending,retrying,succeeded,failed," doc:"Only this status."`
		EventType string `query:"eventType" maxLength:"100" doc:"Only this event type or group (deployment.*)."`
	}
	type deliveriesIn struct {
		ID string `path:"id"`
		DeliveriesQuery
	}
	type deliveriesOut struct {
		Body store.List[webhooks.WebhookDeliverySummary]
	}
	listDeliveries := func(ctx context.Context, ids []string, q DeliveriesQuery) (*deliveriesOut, error) {
		list, err := s.p2.hooks.Deliveries(ctx, ids, webhooks.DeliveryFilter{Status: q.Status, EventType: q.EventType}, q.page())
		if err != nil {
			return nil, s.fail(err)
		}
		return &deliveriesOut{list}, nil
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-webhook-deliveries", Method: http.MethodGet, Path: "/v1/webhooks/{id}/deliveries", Tags: tags,
		Summary:     "A webhook's delivery log",
		Description: "Newest first, without bodies. Filters apply while scanning, so a page can be short: follow next until it is empty."},
		func(ctx context.Context, in *deliveriesIn) (*deliveriesOut, error) {
			if _, err := webhook(ctx, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			return listDeliveries(ctx, []string{in.ID}, in.DeliveriesQuery)
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-project-webhook-deliveries", Method: http.MethodGet, Path: "/v1/projects/{id}/webhook-deliveries", Tags: tags,
		Summary: "Every webhook delivery of a project", Description: "The delivery logs of all the project's webhooks merged, newest first."},
		func(ctx context.Context, in *deliveriesIn) (*deliveriesOut, error) {
			if err := project(ctx, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			hooks, err := s.p2.hooks.List(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			ids := make([]string, len(hooks))
			for i, h := range hooks {
				ids[i] = h.ID
			}
			return listDeliveries(ctx, ids, in.DeliveriesQuery)
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-webhook-delivery", Method: http.MethodGet, Path: "/v1/webhook-deliveries/{id}", Tags: tags,
		Summary: "One delivery", Description: "The body sent and every attempt: request headers (custom values masked), status, duration, response headers and body (cut at webhooks.log.body_limit), and an error that says what to fix."},
		func(ctx context.Context, in *idPath) (*struct{ Body webhooks.WebhookDelivery }, error) {
			d, err := delivery(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body webhooks.WebhookDelivery }{d.Public()}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "redeliver-webhook-delivery", Method: http.MethodPost, Path: "/v1/webhook-deliveries/{id}/redeliver", Tags: tags,
		Summary:     "Redeliver now",
		Description: "Sends the same body again with the same webhook-id (receivers dedupe on it) and answers with the delivery and the new attempt. A scheduled retry still runs if this one fails."},
		func(ctx context.Context, in *idPath) (*struct{ Body webhooks.WebhookDelivery }, error) {
			if _, err := delivery(ctx, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			d, err := s.p2.hooks.Redeliver(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body webhooks.WebhookDelivery }{d.Public()}, nil
		})
}
