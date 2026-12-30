package webhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// Record kinds (store.Record).
const (
	kindEndpoint = "webhook"          // scope project
	kindDelivery = "webhook.delivery" // scope webhook
	kindCursor   = "webhooks.cursor"  // one record, id "dispatch"
)

// Formats an endpoint can receive.
const (
	FormatAuto     = "auto"
	FormatStandard = "standard"
	FormatSlack    = "slack"
	FormatDiscord  = "discord"
)

// Who paused an endpoint.
const (
	PausedByUser     = "user"
	PausedByFailures = "failures"
	PausedByGone     = "gone" // the endpoint answered 410 Gone
)

// WebhookDelivery statuses.
const (
	StatusPending   = "pending"   // the first attempt has not run yet
	StatusRetrying  = "retrying"  // failed at least once, another attempt is scheduled
	StatusSucceeded = "succeeded" // a 2xx answer
	StatusFailed    = "failed"    // out of attempts, or the endpoint is paused or gone
)

// Endpoint is one webhook endpoint as stored. Secret, PrevSecret and the
// Headers values are sealed (secrets.Project scope).
type Endpoint struct {
	ID              string            `json:"id"`
	ProjectID       string            `json:"projectId"`
	Name            string            `json:"name"`
	URL             string            `json:"url"`
	Description     string            `json:"description,omitempty"`
	Events          []string          `json:"events"`
	Environments    []string          `json:"environments,omitempty"`
	Format          string            `json:"format"`
	Secret          string            `json:"secret"`
	PrevSecret      string            `json:"prevSecret,omitempty"`
	PrevSecretUntil *time.Time        `json:"prevSecretUntil,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	Paused          bool              `json:"paused"`
	PausedBy        string            `json:"pausedBy,omitempty"`
	PausedReason    string            `json:"pausedReason,omitempty"`
	PausedAt        *time.Time        `json:"pausedAt,omitempty"`
	FailingSince    *time.Time        `json:"failingSince,omitempty"`
	FailedInARow    int               `json:"failedInARow,omitempty"`
	Recent          []WebhookRecent   `json:"recent,omitempty"`
	CreatedAt       time.Time         `json:"createdAt"`
	UpdatedAt       time.Time         `json:"updatedAt"`
}

// WebhookRecent is one finished delivery, for an endpoint's health dots.
type WebhookRecent struct {
	DeliveryID string    `json:"deliveryId"`
	OK         bool      `json:"ok"`
	StatusCode int       `json:"statusCode,omitempty"`
	At         time.Time `json:"at"`
}

// Webhook is an endpoint as the API shows it: no secrets, header values hidden.
type Webhook struct {
	ID              string          `json:"id"`
	ProjectID       string          `json:"projectId"`
	Name            string          `json:"name"`
	URL             string          `json:"url"`
	Description     string          `json:"description,omitempty"`
	Events          []string        `json:"events"`
	Environments    []string        `json:"environments,omitempty" doc:"Only events of these environments (ids); empty: every environment."`
	Format          string          `json:"format" enum:"auto,standard,slack,discord"`
	EffectiveFormat string          `json:"effectiveFormat" enum:"standard,slack,discord" doc:"What auto resolves to for this URL."`
	HeaderNames     []string        `json:"headerNames,omitempty" doc:"Custom headers sent with every delivery; values are write-only."`
	Paused          bool            `json:"paused"`
	PausedBy        string          `json:"pausedBy,omitempty" enum:"user,failures,gone"`
	PausedReason    string          `json:"pausedReason,omitempty"`
	PausedAt        *time.Time      `json:"pausedAt,omitempty"`
	FailingSince    *time.Time      `json:"failingSince,omitempty" doc:"Every attempt since then failed."`
	PrevSecretUntil *time.Time      `json:"prevSecretUntil,omitempty" doc:"After a rotation, the previous secret also signs until then."`
	Recent          []WebhookRecent `json:"recent" doc:"The newest finished deliveries, oldest first (health dots)."`
	SuccessRate     *float64        `json:"successRate,omitempty" doc:"Share of recent deliveries that succeeded, 0–1; absent with none."`
	CreatedAt       time.Time       `json:"createdAt"`
	UpdatedAt       time.Time       `json:"updatedAt"`
}

func (e *Endpoint) View() Webhook {
	v := Webhook{ID: e.ID, ProjectID: e.ProjectID, Name: e.Name, URL: e.URL, Description: e.Description, Events: e.Events,
		Environments: e.Environments, Format: e.Format, EffectiveFormat: EffectiveFormat(e.Format, e.URL), Paused: e.Paused,
		PausedBy: e.PausedBy, PausedReason: e.PausedReason, PausedAt: e.PausedAt, FailingSince: e.FailingSince,
		Recent: e.Recent, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt}
	if v.Recent == nil {
		v.Recent = []WebhookRecent{}
	}
	if v.Events == nil {
		v.Events = []string{}
	}
	if e.PrevSecretUntil != nil && e.PrevSecret != "" {
		v.PrevSecretUntil = e.PrevSecretUntil
	}
	for k := range e.Headers {
		v.HeaderNames = append(v.HeaderNames, k)
	}
	sortStrings(v.HeaderNames)
	if n := len(e.Recent); n > 0 {
		ok := 0
		for _, r := range e.Recent {
			if r.OK {
				ok++
			}
		}
		rate := float64(ok) / float64(n)
		v.SuccessRate = &rate
	}
	return v
}

// WebhookDelivery is one event sent to one endpoint; its ID is the webhook-id
// header, the same on every attempt, so receivers can dedupe.
type WebhookDelivery struct {
	ID            string           `json:"id"`
	WebhookID     string           `json:"webhookId"`
	ProjectID     string           `json:"projectId"`
	EnvironmentID string           `json:"environmentId,omitempty"`
	EventType     string           `json:"eventType"`
	EventSeq      uint64           `json:"eventSeq,omitempty" doc:"The outbox event it came from."`
	Test          bool             `json:"test,omitempty"`
	Status        string           `json:"status" enum:"pending,retrying,succeeded,failed"`
	Format        string           `json:"format" enum:"standard,slack,discord"`
	Body          json.RawMessage  `json:"body" doc:"Exactly the bytes sent."`
	Attempts      []WebhookAttempt `json:"attempts"`
	NextAttemptAt *time.Time       `json:"nextAttemptAt,omitempty"`
	CreatedAt     time.Time        `json:"createdAt"`
	UpdatedAt     time.Time        `json:"updatedAt"`
	// Token matches the one scheduled job allowed to run the next attempt;
	// a redelivery replaces it, so a stale scheduled job does nothing.
	Token string `json:"token,omitempty"`
	// AutoAttempts counts scheduled attempts (the retry schedule's position); manual ones don't count.
	AutoAttempts int `json:"autoAttempts,omitempty"`
}

// WebhookAttempt is one HTTP request and its outcome.
type WebhookAttempt struct {
	N               int               `json:"n"`
	At              time.Time         `json:"at"`
	DurationMs      int64             `json:"durationMs"`
	Manual          bool              `json:"manual,omitempty" doc:"A redelivery or test someone started."`
	URL             string            `json:"url"`
	RequestHeaders  map[string]string `json:"requestHeaders" doc:"Custom header values are masked."`
	StatusCode      int               `json:"statusCode,omitempty"`
	ResponseHeaders map[string]string `json:"responseHeaders,omitempty"`
	ResponseBody    string            `json:"responseBody,omitempty"`
	Truncated       bool              `json:"truncated,omitempty" doc:"The response body was cut at webhooks.log.body_limit."`
	OK              bool              `json:"ok"`
	ErrorCode       string            `json:"errorCode,omitempty" enum:"dns,refused,tls,timeout,blocked,http,gone,paused,network,config"`
	Error           string            `json:"error,omitempty" doc:"What happened, why, and how to fix it."`

	retryAfter time.Duration // from a 429 or 503 answer; not stored
}

// WebhookDeliverySummary is a delivery in lists and live events: no body, last attempt only.
type WebhookDeliverySummary struct {
	ID            string     `json:"id"`
	WebhookID     string     `json:"webhookId"`
	ProjectID     string     `json:"projectId"`
	EnvironmentID string     `json:"environmentId,omitempty"`
	EventType     string     `json:"eventType"`
	Test          bool       `json:"test,omitempty"`
	Status        string     `json:"status" enum:"pending,retrying,succeeded,failed"`
	Attempts      int        `json:"attempts"`
	StatusCode    int        `json:"statusCode,omitempty" doc:"Of the last attempt."`
	DurationMs    int64      `json:"durationMs,omitempty" doc:"Of the last attempt."`
	Error         string     `json:"error,omitempty" doc:"Of the last attempt."`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

func (d *WebhookDelivery) Summary() WebhookDeliverySummary {
	s := WebhookDeliverySummary{ID: d.ID, WebhookID: d.WebhookID, ProjectID: d.ProjectID, EnvironmentID: d.EnvironmentID, EventType: d.EventType,
		Test: d.Test, Status: d.Status, Attempts: len(d.Attempts), NextAttemptAt: d.NextAttemptAt, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt}
	if n := len(d.Attempts); n > 0 {
		a := d.Attempts[n-1]
		s.StatusCode, s.DurationMs, s.Error = a.StatusCode, a.DurationMs, a.Error
	}
	return s
}

// Public returns d without internal bookkeeping, for the API.
func (d WebhookDelivery) Public() WebhookDelivery {
	d.Token = ""
	if d.Attempts == nil {
		d.Attempts = []WebhookAttempt{}
	}
	return d
}

// ---- records ----

func (s *Service) getEndpoint(ctx context.Context, ops store.Ops, id string) (*Endpoint, error) {
	r, err := ops.GetRecord(ctx, kindEndpoint, id)
	if err != nil {
		return nil, fmt.Errorf("webhook %s: %w", id, err)
	}
	return endpointFrom(r)
}

func endpointFrom(r *store.Record) (*Endpoint, error) {
	var e Endpoint
	if err := json.Unmarshal(r.Data, &e); err != nil {
		return nil, fmt.Errorf("webhook %s: stored data is not readable: %w", r.ID, err)
	}
	e.ID, e.ProjectID, e.CreatedAt, e.UpdatedAt = r.ID, r.ScopeID, r.CreatedAt, r.UpdatedAt
	e.Events = CurrentPatterns(e.Events)
	return &e, nil
}

func (s *Service) putEndpoint(ctx context.Context, ops store.Ops, e *Endpoint) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	r := &store.Record{Kind: kindEndpoint, ID: e.ID, Scope: "project", ScopeID: e.ProjectID, Data: data, CreatedAt: e.CreatedAt}
	if err := ops.PutRecord(ctx, r); err != nil {
		return err
	}
	e.ID, e.CreatedAt, e.UpdatedAt = r.ID, r.CreatedAt, r.UpdatedAt
	return nil
}

// endpoints lists every endpoint of the projects, one query.
func (s *Service) endpoints(ctx context.Context, ops store.Ops, projectIDs ...string) ([]*Endpoint, error) {
	var out []*Endpoint
	p := store.Page{Limit: 10_000}
	for {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: kindEndpoint, Scope: "project", ScopeIDs: projectIDs}, p)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			e, err := endpointFrom(r)
			if err != nil {
				s.log.Warn("skipping an unreadable webhook", "err", err)
				continue
			}
			out = append(out, e)
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

func (s *Service) getDelivery(ctx context.Context, ops store.Ops, id string) (*WebhookDelivery, error) {
	r, err := ops.GetRecord(ctx, kindDelivery, id)
	if err != nil {
		return nil, fmt.Errorf("delivery %s: %w", id, err)
	}
	return deliveryFrom(r)
}

func deliveryFrom(r *store.Record) (*WebhookDelivery, error) {
	var d WebhookDelivery
	if err := json.Unmarshal(r.Data, &d); err != nil {
		return nil, fmt.Errorf("delivery %s: stored data is not readable: %w", r.ID, err)
	}
	d.ID, d.WebhookID, d.CreatedAt, d.UpdatedAt = r.ID, r.ScopeID, r.CreatedAt, r.UpdatedAt
	return &d, nil
}

// putDelivery saves d and tells live clients (project topic) in the same transaction.
func (s *Service) putDelivery(ctx context.Context, tx store.Tx, d *WebhookDelivery) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	r := &store.Record{Kind: kindDelivery, ID: d.ID, Scope: "webhook", ScopeID: d.WebhookID, Data: data, CreatedAt: d.CreatedAt}
	if err := tx.PutRecord(ctx, r); err != nil {
		return err
	}
	d.CreatedAt, d.UpdatedAt = r.CreatedAt, r.UpdatedAt
	return tx.Emit(store.NewEvent(ctx, domain.TopicProject(d.ProjectID), EventDeliveryUpdated, d.ID, d.Summary()))
}

// Live event kinds on project.<id> (not webhook event types: never delivered).
const (
	EventDeliveryUpdated = "webhook.delivery.updated" // payload: WebhookDeliverySummary
	EventEndpointUpdated = "webhook.endpoint.updated" // payload: Webhook
	EventEndpointDeleted = "webhook.endpoint.deleted" // subject: the webhook id
)

// saveEndpoint saves e and emits its live event.
func (s *Service) saveEndpoint(ctx context.Context, tx store.Tx, e *Endpoint) error {
	if err := s.putEndpoint(ctx, tx, e); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicProject(e.ProjectID), EventEndpointUpdated, e.ID, e.View()))
}

// ---- sealing ----

func (s *Service) seal(ctx context.Context, ks secrets.KeyStore, projectID, ad, plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	return s.st.Sealer().Seal(ctx, ks, secrets.Project(projectID), ad, []byte(plain))
}

func (s *Service) open(ctx context.Context, ks secrets.KeyStore, ad, sealed string) (string, error) {
	if sealed == "" || !secrets.IsSealed(sealed) {
		return sealed, nil
	}
	b, err := s.st.Sealer().Open(ctx, ks, ad, sealed)
	return string(b), err
}

func adSecret(id string) string             { return "webhook:" + id + ":secret" }
func adPrevSecret(id string) string         { return "webhook:" + id + ":prev-secret" }
func adHeader(id, name string) string       { return "webhook:" + id + ":header:" + name }
func eventTopicFor(projectID string) string { return domain.TopicProject(projectID) }
