package webhooks

import (
	"context"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
)

// Mapped is one event of the log under its catalog name, for other followers
// of the log (core/automations): the same types, data and words a webhook gets.
type Mapped struct {
	Seq                      uint64
	Type                     string
	ProjectID, EnvironmentID string
	Time                     time.Time
	Data                     any
	Title, Body, Link        string
	Severity                 notify.Severity
	Fields                   map[string]string
}

// Map names an event of the log, or returns nil when the catalog has no type
// for it or it belongs to no project.
func (s *Service) Map(ctx context.Context, ev domain.Event) *Mapped {
	if !mapped(ev.Kind) {
		return nil
	}
	m := s.toEvent(ctx, ev)
	if m == nil || m.ProjectID == "" {
		return nil
	}
	return &Mapped{Seq: m.Seq, Type: m.Type, ProjectID: m.ProjectID, EnvironmentID: m.EnvID, Time: m.Time, Data: m.Data,
		Title: m.Title, Body: m.Body, Link: m.Link, Severity: m.Severity, Fields: m.Fields}
}

// IsMapped reports whether an event kind of the log can have a catalog type.
func IsMapped(kind string) bool { return mapped(kind) }
