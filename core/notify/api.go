package notify

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"
)

// This file is the contract other areas build against (obs alerts, envs
// preview events, ops update notices, webhooks). Keep it backwards compatible.

// Severity orders notifications; channels pick a minimum.
type Severity string

const (
	Info     Severity = "info"
	Warning  Severity = "warning"
	Critical Severity = "critical"
)

// Rank is info 0, warning 1, critical 2 (unknown counts as info).
func (s Severity) Rank() int { return max(slices.Index([]Severity{Info, Warning, Critical}, s), 0) }

// Notification is one thing to tell people about.
type Notification struct {
	Event    string   `json:"event" doc:"A registered event type, e.g. alert.firing, preview.created, update.available."`
	Severity Severity `json:"severity" enum:"info,warning,critical"`
	Title    string   `json:"title" maxLength:"200" doc:"One line, plain text."`
	Body     string   `json:"body,omitempty" maxLength:"4000" doc:"Plain text; line breaks kept."`
	Link     string   `json:"link,omitempty" doc:"Where to look: a dashboard path (/p/…) or an absolute URL."`
	// Scope. ProjectID "" means instance-wide (delivered to admins).
	ProjectID     string `json:"projectId,omitempty"`
	EnvironmentID string `json:"environmentId,omitempty"`
	ResourceID    string `json:"resourceId,omitempty"`
	// UserIDs receive it in-app on top of channel routing (e.g. the person who started a deploy).
	UserIDs []string          `json:"userIds,omitempty"`
	// Only: of those who may read the project nobody but UserIDs hears of it, and its channels do.
	Only   bool              `json:"-"`
	Fields  map[string]string `json:"fields,omitempty" doc:"Key facts, shown as a small table (Slack fields, email rows)."`
	// DedupKey: notifications with the same key within notify.dedup_window are sent once.
	DedupKey string          `json:"dedupKey,omitempty"`
	Data     json.RawMessage `json:"data,omitempty" doc:"Machine-readable payload, passed to webhooks unchanged."`
	// Time is when it happened; Send fills it when zero.
	Time time.Time `json:"time,omitzero"`
	// Unsubscribe, for mail to people outside Kild (status page subscribers,
	// D284): a one-click https unsubscribe URL. Email then carries it as
	// List-Unsubscribe with List-Unsubscribe-Post (RFC 8058) and in the footer.
	Unsubscribe string `json:"-"`
}

// Sender is what other areas depend on (Service implements it), so tests can fake it.
type Sender interface {
	Send(ctx context.Context, n Notification) error
}

// EventType describes an event people can subscribe to. Senders register
// theirs at init time; channels, rules and webhooks list them.
type EventType struct {
	Name        string   `json:"name" doc:"Dotted, e.g. alert.firing."`
	Group       string   `json:"group" doc:"For grouping in pickers: Deployments, Alerts, Previews, Updates…"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Severity    Severity `json:"severity" doc:"The usual severity."`
}

var (
	eventsMu sync.RWMutex
	events   = map[string]EventType{}
)

// RegisterEvent adds (or replaces) an event type. Call from init.
func RegisterEvent(t EventType) {
	eventsMu.Lock()
	defer eventsMu.Unlock()
	events[t.Name] = t
}

// Events lists the registered event types, sorted by group then name.
func Events() []EventType {
	eventsMu.RLock()
	defer eventsMu.RUnlock()
	out := make([]EventType, 0, len(events))
	for _, t := range events {
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b EventType) int {
		if c := strings.Compare(a.Group, b.Group); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// LookupEvent returns a registered event type.
func LookupEvent(name string) (EventType, bool) {
	eventsMu.RLock()
	defer eventsMu.RUnlock()
	t, ok := events[name]
	return t, ok
}

// Match reports whether event matches a subscription pattern: "*", an exact
// name, or a prefix glob like "alert.*".
func Match(pattern, event string) bool {
	switch {
	case pattern == "*" || pattern == event:
		return true
	case strings.HasSuffix(pattern, ".*"):
		return strings.HasPrefix(event, strings.TrimSuffix(pattern, "*"))
	}
	return false
}

// Events other areas send; registered here so the catalog is complete even
// before those areas land. Owners may re-register with better text.
func init() {
	for _, t := range []EventType{
		{"alert.firing", "Alerts", "Alert firing", "A monitor crossed its threshold.", Warning},
		{"alert.resolved", "Alerts", "Alert resolved", "A firing monitor is back to normal.", Info},
		{"preview.created", "Previews", "Preview created", "A pull request got its preview environment.", Info},
		{"preview.removed", "Previews", "Preview removed", "A preview environment was removed after merge or close.", Info},
		{"preview.approval_needed", "Previews", "Preview waits for approval", "A fork pull request waits for someone to approve its preview.", Warning},
		{"update.available", "Updates", "Update available", "A new Kild release is available on your channel.", Info},
		{"update.applied", "Updates", "Update applied", "Kild updated itself.", Info},
		{"update.failed", "Updates", "Update failed", "A self-update failed and was rolled back.", Critical},
		{"webhook.paused", "Webhooks", "Webhook paused", "A webhook endpoint kept failing and was paused.", Warning},
		{"deployment.failed", "Deployments", "Deployment failed", "A build or deploy failed.", Critical},
		{"deployment.crashed", "Deployments", "Service crashed", "A running service crashed.", Critical},
		{"deployment.live", "Deployments", "Deployment live", "A deployment is serving traffic.", Info},
		{"token.expiring", "Security", "Token expiring", "One of your API tokens expires soon.", Warning},
		{"custom.message", "Custom", "Custom notification", "Sent by an app or script through POST /v1/projects/{id}/notifications.", Info},
		{"notify.test", "Custom", "Test notification", "Sent by Send test on a channel.", Info},
	} {
		RegisterEvent(t)
	}
}
