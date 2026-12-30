package webhooks

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

var setMaxHeaders = config.NewInt("webhooks.headers.max", 20,
	config.Desc("Custom headers per webhook", "The most custom headers one webhook may send."),
	config.Range(0, 200), config.IsAdvanced())

// WebhookInput creates a webhook, or (in Update) changes the fields that are set.
type WebhookInput struct {
	Name         *string   `json:"name,omitempty" minLength:"1" maxLength:"100" doc:"Shown in the dashboard and in notifications."`
	URL          *string   `json:"url,omitempty" maxLength:"2048" doc:"https:// (http:// only with webhooks.allow_http). Private addresses are refused unless outbound.allowed_hosts allows them."`
	Description  *string   `json:"description,omitempty" maxLength:"500"`
	Events       *[]string `json:"events,omitempty" maxItems:"200" doc:"Event types (deployment.failed), group globs (deployment.*) or * for everything. See GET /v1/webhooks/event-types."`
	Environments *[]string `json:"environments,omitempty" maxItems:"200" doc:"Environment ids to limit events to; empty: every environment."`
	Format       *string   `json:"format,omitempty" enum:"auto,standard,slack,discord" doc:"auto: Slack or Discord messages for their webhook URLs, Standard Webhooks JSON otherwise."`
	// Headers replaces the custom header set. An empty value keeps the
	// stored value of that header (values are write-only).
	Headers *map[string]string `json:"headers,omitempty" doc:"Custom headers sent with every delivery, e.g. an Authorization token. Values are encrypted at rest and never returned; on update an empty value keeps the stored one and a missing name removes it."`
	Secret  *string            `json:"secret,omitempty" doc:"On create only: bring your own whsec_… secret (24–64 random bytes, base64). Omitted: Kild generates one."`
}

var headerName = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_|~-]{1,100}$`)

// reservedHeaders are set by Kild on every delivery.
var reservedHeaders = []string{"content-type", "content-length", "host", "transfer-encoding", "connection", "webhook-id", "webhook-timestamp", "webhook-signature"}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{store.ErrInvalid}, a...)...)
}

// validate checks in against the project and fills e. creating: Name, URL and Events are required.
func (s *Service) validate(ctx context.Context, e *Endpoint, in WebhookInput, creating bool) error {
	if in.Name != nil {
		e.Name = strings.TrimSpace(*in.Name)
	}
	if e.Name == "" {
		return invalid("the webhook needs a name")
	}
	if in.URL != nil {
		u, err := outbound.CheckURL(*in.URL, setAllowHTTP.Get(s.cfg, config.Instance))
		if err != nil {
			return invalid("url: %v", err)
		}
		e.URL = u.String()
	}
	if e.URL == "" {
		return invalid("the webhook needs a URL (https://…)")
	}
	if in.Description != nil {
		e.Description = strings.TrimSpace(*in.Description)
	}
	if in.Events != nil {
		e.Events = nil
		for _, p := range CurrentPatterns(slices.Clone(*in.Events)) {
			if p = strings.TrimSpace(p); p == "" || slices.Contains(e.Events, p) {
				continue
			}
			if !KnownPattern(p) {
				return invalid("events: %q is not a known event type or group (deployment.*); list them with GET /v1/webhooks/event-types or kild webhooks events", p)
			}
			e.Events = append(e.Events, p)
		}
	}
	if len(e.Events) == 0 {
		return invalid("events: subscribe to at least one event type, a group like deployment.*, or * for everything")
	}
	if in.Environments != nil {
		e.Environments = nil
		if len(*in.Environments) > 0 {
			envs, err := s.st.ListEnvironments(ctx, e.ProjectID)
			if err != nil {
				return err
			}
			for _, id := range *in.Environments {
				if !slices.ContainsFunc(envs, func(x *domain.Environment) bool { return x.ID == id }) {
					return invalid("environments: %s is not an environment of this project", id)
				}
				if !slices.Contains(e.Environments, id) {
					e.Environments = append(e.Environments, id)
				}
			}
		}
	}
	if in.Format != nil {
		e.Format = *in.Format
	}
	if e.Format == "" {
		e.Format = FormatAuto
	}
	if !slices.Contains([]string{FormatAuto, FormatStandard, FormatSlack, FormatDiscord}, e.Format) {
		return invalid("format must be auto, standard, slack or discord")
	}
	if in.Headers != nil {
		if len(*in.Headers) > setMaxHeaders.Get(s.cfg, config.Instance) {
			return invalid("headers: at most %d custom headers (webhooks.headers.max)", setMaxHeaders.Get(s.cfg, config.Instance))
		}
		next := map[string]string{}
		for name, v := range *in.Headers {
			if !headerName.MatchString(name) {
				return invalid("headers: %q is not a valid header name", name)
			}
			if slices.Contains(reservedHeaders, strings.ToLower(name)) {
				return invalid("headers: %s is set by Kild on every delivery and cannot be overridden", name)
			}
			if strings.ContainsAny(v, "\r\n") {
				return invalid("headers: the value of %s contains a line break", name)
			}
			if v == "" {
				old, ok := e.Headers[name]
				if !ok {
					return invalid("headers: %s has no stored value to keep; give it a value", name)
				}
				next[name] = old
				continue
			}
			sealed, err := s.seal(ctx, s.st, e.ProjectID, adHeader(e.ID, name), v)
			if err != nil {
				return err
			}
			next[name] = sealed
		}
		e.Headers = next
	}
	if creating && in.Secret != nil && *in.Secret != "" {
		if _, err := outbound.Sign("check", time.Unix(0, 0), nil, *in.Secret); err != nil {
			return invalid("secret: %v", err)
		}
	}
	return nil
}

// Create adds a webhook to a project. It returns the new signing secret,
// shown to the caller once here (RevealSecret shows it again).
func (s *Service) Create(ctx context.Context, projectID string, in WebhookInput) (*Webhook, string, error) {
	existing, err := s.endpoints(ctx, s.st, projectID)
	if err != nil {
		return nil, "", err
	}
	if max := setMaxPerProject.Get(s.cfg, config.Instance); len(existing) >= max {
		return nil, "", fmt.Errorf("%w: this project already has %d webhooks, the limit (webhooks.max_per_project); delete one or ask an admin to raise it", store.ErrConflict, len(existing))
	}
	e := &Endpoint{ID: domain.NewID("webhook"), ProjectID: projectID}
	if err := s.validate(ctx, e, in, true); err != nil {
		return nil, "", err
	}
	secret := outbound.NewSecret()
	if in.Secret != nil && *in.Secret != "" {
		secret = *in.Secret
	}
	if e.Secret, err = s.seal(ctx, s.st, projectID, adSecret(e.ID), secret); err != nil {
		return nil, "", err
	}
	if err := s.st.Tx(ctx, func(tx store.Tx) error { return s.saveEndpoint(ctx, tx, e) }); err != nil {
		return nil, "", err
	}
	v := e.View()
	return &v, secret, nil
}

// Get returns a stored webhook (for authorisation: its ProjectID).
func (s *Service) Get(ctx context.Context, id string) (*Endpoint, error) {
	return s.getEndpoint(ctx, s.st, id)
}

// List returns a project's webhooks, oldest first.
func (s *Service) List(ctx context.Context, projectID string) ([]Webhook, error) {
	eps, err := s.endpoints(ctx, s.st, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]Webhook, 0, len(eps))
	for _, e := range eps {
		out = append(out, e.View())
	}
	return out, nil
}

// mutate runs fn on the stored endpoint under the lock and saves it.
func (s *Service) mutate(ctx context.Context, id string, fn func(e *Endpoint) error) (*Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out *Endpoint
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		e, err := s.getEndpoint(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := fn(e); err != nil {
			return err
		}
		out = e
		return s.saveEndpoint(ctx, tx, e)
	})
	return out, err
}

// Update changes the fields set in in.
func (s *Service) Update(ctx context.Context, id string, in WebhookInput) (*Webhook, error) {
	if in.Secret != nil {
		return nil, invalid("secret cannot be set on update; use rotate-secret")
	}
	e, err := s.mutate(ctx, id, func(e *Endpoint) error { return s.validate(ctx, e, in, false) })
	if err != nil {
		return nil, err
	}
	v := e.View()
	return &v, nil
}

// Delete removes a webhook. Its deliveries stay readable by id until
// webhooks.log.retention prunes them; queued attempts do nothing.
func (s *Service) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.Tx(ctx, func(tx store.Tx) error {
		e, err := s.getEndpoint(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := tx.DeleteRecord(ctx, kindEndpoint, id); err != nil {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, eventTopicFor(e.ProjectID), EventEndpointDeleted, id, map[string]string{"id": id, "projectId": e.ProjectID}))
	})
}

// RotateSecret makes a new signing secret. The previous one keeps signing
// (a second signature) for webhooks.secret.rotation_overlap.
func (s *Service) RotateSecret(ctx context.Context, id string) (*Webhook, string, error) {
	secret := outbound.NewSecret()
	e, err := s.mutate(ctx, id, func(e *Endpoint) error {
		cur, err := s.open(ctx, s.st, adSecret(e.ID), e.Secret)
		if err != nil {
			return err
		}
		if overlap := setOverlap.Get(s.cfg, config.Instance); overlap > 0 {
			until := s.now().Add(overlap)
			if e.PrevSecret, err = s.seal(ctx, s.st, e.ProjectID, adPrevSecret(e.ID), cur); err != nil {
				return err
			}
			e.PrevSecretUntil = &until
		} else {
			e.PrevSecret, e.PrevSecretUntil = "", nil
		}
		e.Secret, err = s.seal(ctx, s.st, e.ProjectID, adSecret(e.ID), secret)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	v := e.View()
	return &v, secret, nil
}

// WebhookSecrets are a webhook's signing secrets in plain text.
type WebhookSecrets struct {
	Secret          string     `json:"secret" doc:"The current whsec_… secret."`
	Previous        string     `json:"previous,omitempty" doc:"The previous secret while it still signs (after a rotation)."`
	PreviousExpires *time.Time `json:"previousExpires,omitempty"`
}

// RevealSecret decrypts the signing secrets.
func (s *Service) RevealSecret(ctx context.Context, id string) (*WebhookSecrets, error) {
	e, err := s.getEndpoint(ctx, s.st, id)
	if err != nil {
		return nil, err
	}
	out := &WebhookSecrets{}
	if out.Secret, err = s.open(ctx, s.st, adSecret(e.ID), e.Secret); err != nil {
		return nil, err
	}
	if e.PrevSecret != "" && e.PrevSecretUntil != nil && s.now().Before(*e.PrevSecretUntil) {
		if out.Previous, err = s.open(ctx, s.st, adPrevSecret(e.ID), e.PrevSecret); err != nil {
			return nil, err
		}
		out.PreviousExpires = e.PrevSecretUntil
	}
	return out, nil
}

// Pause stops deliveries until Resume. Scheduled attempts fail as paused.
func (s *Service) Pause(ctx context.Context, id, reason string) (*Webhook, error) {
	e, err := s.mutate(ctx, id, func(e *Endpoint) error {
		e.pause(PausedByUser, nonEmpty(strings.TrimSpace(reason), "paused by hand"), s.now())
		return nil
	})
	if err != nil {
		return nil, err
	}
	v := e.View()
	return &v, nil
}

// Resume clears a pause and the failure streak.
func (s *Service) Resume(ctx context.Context, id string) (*Webhook, error) {
	e, err := s.mutate(ctx, id, func(e *Endpoint) error {
		e.Paused, e.PausedBy, e.PausedReason, e.PausedAt = false, "", "", nil
		e.FailingSince, e.FailedInARow = nil, 0
		return nil
	})
	if err != nil {
		return nil, err
	}
	v := e.View()
	return &v, nil
}

// SendTest sends a webhook.test event now (even when paused) and returns
// the delivery with the attempt's result.
func (s *Service) SendTest(ctx context.Context, id string) (*WebhookDelivery, error) {
	e, err := s.getEndpoint(ctx, s.st, id)
	if err != nil {
		return nil, err
	}
	ev := &event{Type: TypeTest, ProjectID: e.ProjectID, Time: s.now().UTC(), Severity: notify.Info,
		Title: "Test event for “" + e.Name + "”", Body: "If you can read this, Kild can reach this webhook.",
		Link: "/p/" + e.ProjectID + "/webhooks?webhook=" + e.ID,
		Data: TestData{Message: "This is a test event from Kild.", Webhook: Ref{ID: e.ID, Name: e.Name}, Project: Ref{ID: e.ProjectID, Name: s.projectName(ctx, e.ProjectID)}}}
	d, err := s.newDelivery(e, ev)
	if err != nil {
		return nil, err
	}
	if err := s.st.Tx(ctx, func(tx store.Tx) error { return s.putDelivery(ctx, tx, d) }); err != nil {
		return nil, err
	}
	return s.attempt(ctx, d.ID, "")
}

// Delivery returns one delivery with its attempts.
func (s *Service) Delivery(ctx context.Context, id string) (*WebhookDelivery, error) {
	return s.getDelivery(ctx, s.st, id)
}

// Redeliver sends a delivery again now, with the same webhook-id, and
// returns it with the new attempt. A pending retry still runs if this fails.
func (s *Service) Redeliver(ctx context.Context, id string) (*WebhookDelivery, error) {
	return s.attempt(ctx, id, "")
}

// ResendFailed queues a fresh retry schedule for every failed delivery of
// the webhook created since since (at most webhooks.resend.max). Tests are skipped.
func (s *Service) ResendFailed(ctx context.Context, webhookID string, since time.Time) (int, error) {
	if _, err := s.getEndpoint(ctx, s.st, webhookID); err != nil {
		return 0, err
	}
	limit := setResendMax.Get(s.cfg, config.Instance)
	var ids []string
	p := store.Page{Limit: 500}
scan:
	for {
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindDelivery, Scope: "webhook", ScopeIDs: []string{webhookID}, Newest: true}, p)
		if err != nil {
			return 0, err
		}
		for _, r := range l.Items {
			if r.CreatedAt.Before(since) {
				break scan
			}
			d, err := deliveryFrom(r)
			if err == nil && d.Status == StatusFailed && !d.Test {
				ids = append(ids, d.ID)
				if len(ids) >= limit {
					break scan
				}
			}
		}
		if l.Next == "" {
			break
		}
		p.After = l.Next
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		for _, id := range ids {
			d, err := s.getDelivery(ctx, tx, id)
			if err != nil {
				return err
			}
			d.Status, d.AutoAttempts = StatusPending, 0
			if err := s.schedule(ctx, tx, d, s.now()); err != nil {
				return err
			}
		}
		return nil
	})
	return len(ids), err
}

// DeliveryFilter narrows a delivery list.
type DeliveryFilter struct {
	Status    string // pending, retrying, succeeded, failed; "" = all
	EventType string // an event type or pattern (deployment.*); "" = all
}

// Deliveries lists the deliveries of the webhooks, newest first. Filters
// are applied while scanning, so a page may hold fewer items than asked
// for; follow Next until it is empty.
func (s *Service) Deliveries(ctx context.Context, webhookIDs []string, f DeliveryFilter, p store.Page) (store.List[WebhookDeliverySummary], error) {
	out := store.List[WebhookDeliverySummary]{Items: []WebhookDeliverySummary{}}
	if len(webhookIDs) == 0 {
		return out, nil
	}
	want := store.Limit(s.cfg, p)
	scan := store.Page{After: p.After, Limit: max(want, 100)}
	for round := 0; round < 20 && len(out.Items) < want; round++ { // at most 20 scans per page
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindDelivery, Scope: "webhook", ScopeIDs: webhookIDs, Newest: true}, scan)
		if err != nil {
			return out, err
		}
		for _, r := range l.Items {
			out.Next = r.ID
			d, err := deliveryFrom(r)
			if err != nil {
				continue
			}
			if (f.Status == "" || d.Status == f.Status) && (f.EventType == "" || notify.Match(f.EventType, d.EventType)) {
				out.Items = append(out.Items, d.Summary())
				if len(out.Items) == want {
					return out, nil
				}
			}
		}
		if l.Next == "" {
			out.Next = ""
			return out, nil
		}
		scan.After = l.Next
	}
	return out, nil
}
