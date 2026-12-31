package main

// Local views of server types for the client commands (notify.go, webhooks.go,
// obs.go, cli_cronmon.go, cli_router.go, cli_layers.go). Importing core/notify, core/webhooks,
// core/monitors, core/cronmon, core/router/edge or core/api for their types
// would link the server (core/store, core/deploy) into the slim CLI build
// (go build -tags usercli, D175), so each view lists only the fields the CLI
// reads. A view that the CLI prints with --json embeds rawJSON: it re-encodes
// the server's exact object, so --json never loses a field the view skips.

import (
	"encoding/json"
	"time"

	"github.com/lu2000luk/kild/core/layers"
	"github.com/lu2000luk/kild/core/router"
)

// rawJSON keeps the bytes a view was decoded from. Its MarshalJSON is promoted
// to the view, so printJSON writes the server's object untouched.
type rawJSON struct{ raw json.RawMessage }

func (r rawJSON) MarshalJSON() ([]byte, error) {
	if r.raw == nil {
		return []byte("null"), nil
	}
	return r.raw, nil
}

// keep records b and decodes it into v (the view under a method-less alias, so
// decoding does not recurse into the view's own UnmarshalJSON).
func (r *rawJSON) keep(b []byte, v any) error {
	r.raw = append(json.RawMessage(nil), b...)
	return json.Unmarshal(b, v)
}

// ---- core/notify ----

type severity string

const (
	sevWarning  severity = "warning"
	sevCritical severity = "critical"

	channelEmail = "email"
	scopeProject = "project"
)

type notificationChannel struct {
	rawJSON
	ID             string     `json:"id"`
	Scope          string     `json:"scope"`
	Name           string     `json:"name"`
	Type           string     `json:"type"`
	Enabled        bool       `json:"enabled"`
	Emails         []string   `json:"emails,omitempty"`
	URL            string     `json:"url,omitempty"`
	Events         []string   `json:"events"`
	MinSeverity    severity   `json:"minSeverity"`
	ProjectIDs     []string   `json:"projectIds,omitempty"`
	EnvironmentIDs []string   `json:"environmentIds,omitempty"`
	LastSuccessAt  *time.Time `json:"lastSuccessAt,omitempty"`
	LastError      string     `json:"lastError,omitempty"`
	Failures       int        `json:"failures"`
}

func (v *notificationChannel) UnmarshalJSON(b []byte) error {
	type plain notificationChannel
	return v.keep(b, (*plain)(v))
}

// notificationChannelCreated is the create answer: the channel plus its signing
// secret, shown once.
type notificationChannelCreated struct {
	notificationChannel        // its raw copy is the whole answer, secret included
	Secret              string `json:"secret,omitempty"`
}

func (v *notificationChannelCreated) UnmarshalJSON(b []byte) error {
	if err := v.notificationChannel.UnmarshalJSON(b); err != nil {
		return err
	}
	var s struct {
		Secret string `json:"secret"`
	}
	err := json.Unmarshal(b, &s)
	v.Secret = s.Secret
	return err
}

// notificationChannelInput is the request body of create and update; nil
// fields are left out (the server keeps them).
type notificationChannelInput struct {
	Name           *string   `json:"name,omitempty"`
	Type           *string   `json:"type,omitempty"`
	Enabled        *bool     `json:"enabled,omitempty"`
	Emails         *[]string `json:"emails,omitempty"`
	URL            *string   `json:"url,omitempty"`
	Events         *[]string `json:"events,omitempty"`
	MinSeverity    *severity `json:"minSeverity,omitempty"`
	ProjectIDs     *[]string `json:"projectIds,omitempty"`
	EnvironmentIDs *[]string `json:"environmentIds,omitempty"`
}

type channelTestResult struct {
	rawJSON
	OK         bool   `json:"ok"`
	DurationMs int64  `json:"durationMs"`
	Message    string `json:"message"`
	Fix        string `json:"fix,omitempty"`
}

func (v *channelTestResult) UnmarshalJSON(b []byte) error {
	type plain channelTestResult
	return v.keep(b, (*plain)(v))
}

type inboxItem struct {
	ID        string    `json:"id"`
	Event     string    `json:"event"`
	Severity  severity  `json:"severity"`
	Title     string    `json:"title"`
	Body      string    `json:"body,omitempty"`
	ProjectID string    `json:"projectId,omitempty"`
	Read      bool      `json:"read"`
	CreatedAt time.Time `json:"createdAt"`
}

type inboxPage struct {
	rawJSON
	Items  []inboxItem `json:"items"`
	Next   string      `json:"next,omitempty"`
	Unread int         `json:"unread"`
}

func (v *inboxPage) UnmarshalJSON(b []byte) error {
	type plain inboxPage
	return v.keep(b, (*plain)(v))
}

type eventType struct {
	rawJSON
	Name        string   `json:"name"`
	Group       string   `json:"group"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Severity    severity `json:"severity"`
}

func (v *eventType) UnmarshalJSON(b []byte) error {
	type plain eventType
	return v.keep(b, (*plain)(v))
}

// ---- core/webhooks ----

const (
	deliveryRetrying  = "retrying"
	deliverySucceeded = "succeeded"
	deliveryFailed    = "failed"
)

type webhook struct {
	rawJSON
	ID              string          `json:"id"`
	ProjectID       string          `json:"projectId"`
	Name            string          `json:"name"`
	URL             string          `json:"url"`
	Description     string          `json:"description,omitempty"`
	Events          []string        `json:"events"`
	Environments    []string        `json:"environments,omitempty"`
	Format          string          `json:"format"`
	EffectiveFormat string          `json:"effectiveFormat"`
	Paused          bool            `json:"paused"`
	PausedReason    string          `json:"pausedReason,omitempty"`
	FailingSince    *time.Time      `json:"failingSince,omitempty"`
	PrevSecretUntil *time.Time      `json:"prevSecretUntil,omitempty"`
	Recent          []webhookRecent `json:"recent"`
	SuccessRate     *float64        `json:"successRate,omitempty"`
	CreatedAt       time.Time       `json:"createdAt"`
}

func (v *webhook) UnmarshalJSON(b []byte) error {
	type plain webhook
	return v.keep(b, (*plain)(v))
}

type webhookRecent struct {
	DeliveryID string    `json:"deliveryId"`
	OK         bool      `json:"ok"`
	StatusCode int       `json:"statusCode,omitempty"`
	At         time.Time `json:"at"`
}

type webhookAttempt struct {
	N          int       `json:"n"`
	At         time.Time `json:"at"`
	DurationMs int64     `json:"durationMs"`
	Manual     bool      `json:"manual,omitempty"`
	URL        string    `json:"url"`
	StatusCode int       `json:"statusCode,omitempty"`
	OK         bool      `json:"ok"`
	ErrorCode  string    `json:"errorCode,omitempty"`
	Error      string    `json:"error,omitempty"`
}

type webhookEventType struct {
	rawJSON
	Name        string `json:"name"`
	Group       string `json:"group"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

func (v *webhookEventType) UnmarshalJSON(b []byte) error {
	type plain webhookEventType
	return v.keep(b, (*plain)(v))
}

type webhookInput struct {
	Name         *string            `json:"name,omitempty"`
	URL          *string            `json:"url,omitempty"`
	Description  *string            `json:"description,omitempty"`
	Events       *[]string          `json:"events,omitempty"`
	Environments *[]string          `json:"environments,omitempty"`
	Format       *string            `json:"format,omitempty"`
	Headers      *map[string]string `json:"headers,omitempty"`
	Secret       *string            `json:"secret,omitempty"`
}

type webhookDelivery struct {
	rawJSON
	ID            string           `json:"id"`
	WebhookID     string           `json:"webhookId"`
	EventType     string           `json:"eventType"`
	Test          bool             `json:"test,omitempty"`
	Status        string           `json:"status"`
	Format        string           `json:"format"`
	Body          json.RawMessage  `json:"body"`
	Attempts      []webhookAttempt `json:"attempts"`
	NextAttemptAt *time.Time       `json:"nextAttemptAt,omitempty"`
	CreatedAt     time.Time        `json:"createdAt"`
}

func (v *webhookDelivery) UnmarshalJSON(b []byte) error {
	type plain webhookDelivery
	return v.keep(b, (*plain)(v))
}

type webhookDeliverySummary struct {
	rawJSON
	ID            string     `json:"id"`
	EventType     string     `json:"eventType"`
	Test          bool       `json:"test,omitempty"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	StatusCode    int        `json:"statusCode,omitempty"`
	DurationMs    int64      `json:"durationMs,omitempty"`
	Error         string     `json:"error,omitempty"`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
}

func (v *webhookDeliverySummary) UnmarshalJSON(b []byte) error {
	type plain webhookDeliverySummary
	return v.keep(b, (*plain)(v))
}

type webhookSecrets struct {
	rawJSON
	Secret          string     `json:"secret"`
	Previous        string     `json:"previous,omitempty"`
	PreviousExpires *time.Time `json:"previousExpires,omitempty"`
}

func (v *webhookSecrets) UnmarshalJSON(b []byte) error {
	type plain webhookSecrets
	return v.keep(b, (*plain)(v))
}

// ---- core/monitors, core/cronmon ----

const (
	alertPending   = "pending"
	alertFiring    = "firing"
	alertResolving = "resolving"
	alertPaused    = "paused"
)

type monitor struct {
	rawJSON
	ID    string       `json:"id"`
	Name  string       `json:"name"`
	Kind  string       `json:"kind"`
	State *alertState  `json:"state,omitempty"`
	Cron  *monitorCron `json:"cron,omitempty"`
}

func (v *monitor) UnmarshalJSON(b []byte) error {
	type plain monitor
	return v.keep(b, (*plain)(v))
}

type monitorCron struct {
	Source string `json:"source"`
}

type alertState struct {
	rawJSON
	State         string    `json:"state"`
	Since         time.Time `json:"since"`
	Message       string    `json:"message,omitempty"`
	Error         string    `json:"error,omitempty"`
	AckBy         string    `json:"ackBy,omitempty"`
	SilencedUntil time.Time `json:"silencedUntil,omitzero"`
}

func (v *alertState) UnmarshalJSON(b []byte) error {
	type plain alertState
	return v.keep(b, (*plain)(v))
}

type checkResult struct {
	rawJSON
	Breach  bool   `json:"breach"`
	Message string `json:"message"`
	Error   string `json:"error,omitempty"`
}

func (v *checkResult) UnmarshalJSON(b []byte) error {
	type plain checkResult
	return v.keep(b, (*plain)(v))
}

type alertEvent struct {
	rawJSON
	Kind    string    `json:"kind"`
	From    string    `json:"from,omitempty"`
	To      string    `json:"to,omitempty"`
	Message string    `json:"message,omitempty"`
	Time    time.Time `json:"time"`
}

func (v *alertEvent) UnmarshalJSON(b []byte) error {
	type plain alertEvent
	return v.keep(b, (*plain)(v))
}

// cronMonitorView mirrors core/api.CronMonitorView.
type cronMonitorView struct {
	rawJSON
	Status struct {
		State   string `json:"state"`
		Message string `json:"message"`
	} `json:"status"`
	Runs    []cronRun `json:"runs"`
	PingURL string    `json:"pingUrl,omitempty"`
	Error   string    `json:"error,omitempty"`
}

func (v *cronMonitorView) UnmarshalJSON(b []byte) error {
	type plain cronMonitorView
	return v.keep(b, (*plain)(v))
}

type cronRun struct {
	ScheduledAt *time.Time `json:"scheduledAt,omitempty"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	Status      string     `json:"status"`
	DurationMs  int64      `json:"durationMs,omitempty"`
	Message     string     `json:"message,omitempty"`
	Problems    []string   `json:"problems,omitempty"`
}

// ---- core/router/edge ----

// certificate mirrors edge.Certificate (core/router itself is store-free).
type certificate struct {
	rawJSON
	ID   string `json:"id"`
	Name string `json:"name"`
	router.CertInfo
	Pending  bool     `json:"pending,omitempty"`
	CSR      string   `json:"csr,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	InUse    []string `json:"inUse,omitempty"`
}

func (v *certificate) UnmarshalJSON(b []byte) error {
	type plain certificate
	return v.keep(b, (*plain)(v))
}

// ---- core/api: the layers of builds (core/layers itself is store-free) ----

type cacheLayer struct {
	Kind   layers.Kind `json:"kind"`
	Label  string      `json:"label"`
	Bytes  int64       `json:"bytes"`
	UsedAt string      `json:"usedAt"`
	Busy   bool        `json:"busy,omitempty"`
	Never  bool        `json:"never,omitempty"`
	GoesAt string      `json:"goesAt,omitempty"`
	Users  []struct {
		Project string `json:"project"`
		Service string `json:"service"`
	} `json:"users"`
	Others bool `json:"others,omitempty"`
}

type cacheLayers struct {
	rawJSON
	Items  []cacheLayer `json:"items"`
	Total  int          `json:"total"`
	Bytes  int64        `json:"bytes"`
	Hidden int          `json:"hidden,omitempty"`
}

func (v *cacheLayers) UnmarshalJSON(b []byte) error {
	type plain cacheLayers
	return v.keep(b, (*plain)(v))
}

type cacheSteps struct {
	rawJSON
	Service string     `json:"service"`
	Builds  []struct{} `json:"builds"`
	Steps   []struct {
		Label  string      `json:"label"`
		Step   string      `json:"step"`
		Kind   layers.Kind `json:"kind"`
		Bytes  int64       `json:"bytes"`
		Cells  []string    `json:"cells"`
		TookMs int64       `json:"tookMs"`
		Keep   string      `json:"keep"`
		Hours  int64       `json:"hours,omitempty"`
	} `json:"steps"`
	Broke *struct {
		Row   int      `json:"row"`
		Why   string   `json:"why"`
		Files []string `json:"files"`
	} `json:"broke,omitempty"`
	Reused  float64 `json:"reused"`
	SavedMs int64   `json:"savedMs"`
	Tip     string  `json:"tip,omitempty"`
}

func (v *cacheSteps) UnmarshalJSON(b []byte) error {
	type plain cacheSteps
	return v.keep(b, (*plain)(v))
}

type cachePreview struct {
	rawJSON
	Token  string       `json:"token,omitempty"`
	Layers int          `json:"layers"`
	Bytes  int64        `json:"bytes"`
	Total  int          `json:"total"`
	Items  []cacheLayer `json:"items"`
	Stays  []struct {
		Why    string `json:"why"`
		Layers int    `json:"layers"`
	} `json:"stays"`
	Slower []struct {
		Service string `json:"service"`
		Ms      int64  `json:"ms"`
	} `json:"slower"`
	Confirm string `json:"confirm,omitempty"`
}

func (v *cachePreview) UnmarshalJSON(b []byte) error {
	type plain cachePreview
	return v.keep(b, (*plain)(v))
}

type cacheFreed struct {
	Deleted    int      `json:"deleted"`
	FreedBytes int64    `json:"freedBytes"`
	Kept       int      `json:"kept"`
	Errors     []string `json:"errors,omitempty"`
}

type cacheRules struct {
	Rules        []layers.Rule    `json:"rules"`
	Limits       map[string]int64 `json:"limits"`
	MaxAgeMs     int64            `json:"maxAgeMs"`
	MaxAgeOwn    bool             `json:"maxAgeOwn"`
	MaxBytes     int64            `json:"maxBytes"`
	ImagesMax    int64            `json:"imagesMaxBytes"`
	BuilderBytes int64            `json:"builderBytes"`
}

// cacheRulesChange: what is absent stays as it is.
type cacheRulesChange struct {
	ProjectID string            `json:"projectId,omitempty"`
	Rules     *[]layers.Rule    `json:"rules,omitempty"`
	Limits    *map[string]int64 `json:"limits,omitempty"`
	MaxAgeMs  *int64            `json:"maxAgeMs,omitempty"`
	MaxBytes  *int64            `json:"maxBytes,omitempty"`
	ImagesMax *int64            `json:"imagesMaxBytes,omitempty"`
	Confirm   string            `json:"confirm,omitempty"`
}
