package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Inbox entries are records of kind notify.inbox whose Scope is the read
// state ("unread" or "read") and ScopeID the user: the unread filter and the
// unread count are then one indexed query each, with no migration.
const (
	scopeUnread = "unread"
	scopeRead   = "read"
)

// InboxItem is one entry of a person's in-app inbox.
type InboxItem struct {
	ID            string            `json:"id"`
	Event         string            `json:"event"`
	Severity      Severity          `json:"severity" enum:"info,warning,critical"`
	Title         string            `json:"title"`
	Body          string            `json:"body,omitempty"`
	Link          string            `json:"link,omitempty"`
	ProjectID     string            `json:"projectId,omitempty"`
	EnvironmentID string            `json:"environmentId,omitempty"`
	ResourceID    string            `json:"resourceId,omitempty"`
	Fields        map[string]string `json:"fields,omitempty"`
	Read          bool              `json:"read"`
	ReadAt        *time.Time        `json:"readAt,omitempty"`
	CreatedAt     time.Time         `json:"createdAt"`
}

// InboxPage is one page of the inbox, newest first.
type InboxPage struct {
	Items  []InboxItem `json:"items"`
	Next   string      `json:"next,omitempty"`
	Unread int         `json:"unread" doc:"Unread entries, counted up to notify.inbox.unread_cap."`
}

func inboxFrom(n Notification) InboxItem {
	return InboxItem{Event: n.Event, Severity: n.Severity, Title: n.Title, Body: n.Body, Link: n.Link,
		ProjectID: n.ProjectID, EnvironmentID: n.EnvironmentID, ResourceID: n.ResourceID, Fields: n.Fields}
}

func (it InboxItem) record(userID string) *store.Record {
	scope := scopeUnread
	if it.Read {
		scope = scopeRead
	}
	data, _ := json.Marshal(it)
	return &store.Record{Kind: kindInbox, ID: it.ID, Scope: scope, ScopeID: userID, Data: data, CreatedAt: it.CreatedAt}
}

func inboxItem(r *store.Record) InboxItem {
	var it InboxItem
	_ = json.Unmarshal(r.Data, &it)
	it.ID, it.CreatedAt, it.Read = r.ID, r.CreatedAt, r.Scope == scopeRead
	return it
}

// Inbox lists a user's entries, newest first.
func (s *Service) Inbox(ctx context.Context, userID string, unreadOnly bool, p store.Page) (*InboxPage, error) {
	f := store.RecordFilter{Kind: kindInbox, ScopeIDs: []string{userID}, Newest: true}
	if unreadOnly {
		f.Scope = scopeUnread
	}
	l, err := s.st.ListRecords(ctx, f, p)
	if err != nil {
		return nil, err
	}
	out := &InboxPage{Items: make([]InboxItem, 0, len(l.Items)), Next: l.Next}
	for _, r := range l.Items {
		out.Items = append(out.Items, inboxItem(r))
	}
	out.Unread, err = s.Unread(ctx, userID)
	return out, err
}

// Unread counts unread entries up to notify.inbox.unread_cap.
func (s *Service) Unread(ctx context.Context, userID string) (int, error) {
	return s.unread(ctx, s.st, userID)
}

func (s *Service) unread(ctx context.Context, ops store.Ops, userID string) (int, error) {
	l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: kindInbox, Scope: scopeUnread, ScopeIDs: []string{userID}},
		store.Page{Limit: setInboxUnreadCap.Get(s.cfg, config.Instance)})
	return len(l.Items), err
}

// MarkRead sets the read state of the user's entries (ids "" or unknown are skipped) and returns the unread count.
func (s *Service) MarkRead(ctx context.Context, userID string, ids []string, read bool) (int, error) {
	return s.change(ctx, userID, func(tx store.Tx) error {
		for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
			r, err := tx.GetRecord(ctx, kindInbox, id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if r.ScopeID != userID {
				continue // someone else's: not revealed
			}
			if err := setRead(ctx, tx, r, read); err != nil {
				return err
			}
		}
		return nil
	})
}

// MarkAllRead marks every unread entry read.
func (s *Service) MarkAllRead(ctx context.Context, userID string) (int, error) {
	return s.change(ctx, userID, func(tx store.Tx) error {
		p := store.Page{Limit: 100_000}
		for {
			l, err := tx.ListRecords(ctx, store.RecordFilter{Kind: kindInbox, Scope: scopeUnread, ScopeIDs: []string{userID}}, p)
			if err != nil {
				return err
			}
			for _, r := range l.Items {
				if err := setRead(ctx, tx, r, true); err != nil {
					return err
				}
			}
			if l.Next == "" {
				return nil
			}
			p.After = l.Next
		}
	})
}

// DeleteInbox deletes one of the user's entries.
func (s *Service) DeleteInbox(ctx context.Context, userID, id string) (int, error) {
	return s.change(ctx, userID, func(tx store.Tx) error {
		r, err := tx.GetRecord(ctx, kindInbox, id)
		if err == nil && r.ScopeID != userID {
			err = fmt.Errorf("notification %s: %w", id, store.ErrNotFound)
		}
		if err != nil {
			return err
		}
		return tx.DeleteRecord(ctx, kindInbox, id)
	})
}

// DeleteInboxMany deletes several of the user's entries; unknown ids and other people's are skipped.
func (s *Service) DeleteInboxMany(ctx context.Context, userID string, ids []string) (int, error) {
	return s.change(ctx, userID, func(tx store.Tx) error {
		for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
			r, err := tx.GetRecord(ctx, kindInbox, id)
			if errors.Is(err, store.ErrNotFound) || err == nil && r.ScopeID != userID {
				continue
			}
			if err != nil {
				return err
			}
			if err := tx.DeleteRecord(ctx, kindInbox, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// ClearRead deletes every read entry of the user and says how many.
func (s *Service) ClearRead(ctx context.Context, userID string) (int, error) {
	n := 0
	_, err := s.change(ctx, userID, func(tx store.Tx) error {
		p := store.Page{Limit: 100_000}
		for {
			l, err := tx.ListRecords(ctx, store.RecordFilter{Kind: kindInbox, Scope: scopeRead, ScopeIDs: []string{userID}}, p)
			if err != nil {
				return err
			}
			for _, r := range l.Items {
				if err := tx.DeleteRecord(ctx, kindInbox, r.ID); err != nil {
					return err
				}
				n++
			}
			if l.Next == "" {
				return nil
			}
			p.After = l.Next
		}
	})
	return n, err
}

// change runs fn and tells the user's other tabs the new unread count.
func (s *Service) change(ctx context.Context, userID string, fn func(tx store.Tx) error) (int, error) {
	var unread int
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		var err error
		if unread, err = s.unread(ctx, tx, userID); err != nil {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicUser(userID), EvInboxChanged, userID, map[string]int{"unread": unread}))
	})
	return unread, err
}

func setRead(ctx context.Context, tx store.Tx, r *store.Record, read bool) error {
	if (r.Scope == scopeRead) == read {
		return nil
	}
	it := inboxItem(r)
	it.Read, it.ReadAt = read, nil
	if read {
		now := time.Now().UTC()
		it.ReadAt = &now
	}
	return tx.PutRecord(ctx, it.record(r.ScopeID))
}

// ---- preferences ----

// NotificationPrefs are a person's notification preferences (record notify.prefs, id = user id).
type NotificationPrefs struct {
	Muted      []string   `json:"muted" maxItems:"200" doc:"Event patterns never delivered to you, on any channel or in-app."`
	QuietHours QuietHours `json:"quietHours"`
}

// QuietHours hold back your personal email, Slack, Discord and webhook
// deliveries (not critical ones, not the inbox) until the window ends.
type QuietHours struct {
	Enabled  bool   `json:"enabled"`
	Start    string `json:"start" pattern:"^([01][0-9]|2[0-3]):[0-5][0-9]$" doc:"HH:MM, e.g. 22:00."`
	End      string `json:"end" pattern:"^([01][0-9]|2[0-3]):[0-5][0-9]$" doc:"HH:MM, e.g. 07:00."`
	Timezone string `json:"timezone" doc:"IANA time zone, e.g. Europe/Rome. Empty: UTC."`
}

func defaultPrefs() NotificationPrefs {
	return NotificationPrefs{Muted: []string{}, QuietHours: QuietHours{Start: "22:00", End: "07:00", Timezone: "UTC"}}
}

func (p NotificationPrefs) muted(event string) bool {
	return slices.ContainsFunc(p.Muted, func(pat string) bool { return Match(pat, event) })
}

// until returns when the quiet window around now ends, or zero when not quiet.
func (q QuietHours) until(now time.Time) time.Time {
	if !q.Enabled {
		return time.Time{}
	}
	loc, err := time.LoadLocation(q.Timezone)
	if err != nil {
		loc = time.UTC
	}
	start, ok1 := clock(q.Start)
	end, ok2 := clock(q.End)
	if !ok1 || !ok2 || start == end {
		return time.Time{}
	}
	t := now.In(loc)
	mid := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
	cur := t.Sub(mid)
	switch {
	case start < end && cur >= start && cur < end: // same-day window
		return mid.Add(end)
	case start > end && cur >= start: // overnight, before midnight
		return mid.AddDate(0, 0, 1).Add(end)
	case start > end && cur < end: // overnight, after midnight
		return mid.Add(end)
	}
	return time.Time{}
}

func clock(s string) (time.Duration, bool) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, false
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, true
}

// Prefs returns a user's preferences (defaults when none are stored).
func (s *Service) Prefs(ctx context.Context, userID string) (NotificationPrefs, error) {
	m, err := s.prefsOf(ctx, []string{userID})
	return m[userID], err
}

// SetPrefs validates and stores a user's preferences.
func (s *Service) SetPrefs(ctx context.Context, userID string, p NotificationPrefs) (NotificationPrefs, error) {
	var muted []string
	for _, m := range p.Muted {
		if m = strings.TrimSpace(m); m != "" && !slices.Contains(muted, m) {
			if !validPattern(m) {
				return p, invalidf("muted: %q matches no event", m)
			}
			muted = append(muted, m)
		}
	}
	p.Muted = muted
	if p.Muted == nil {
		p.Muted = []string{}
	}
	if p.QuietHours.Timezone == "" {
		p.QuietHours.Timezone = "UTC"
	}
	if _, err := time.LoadLocation(p.QuietHours.Timezone); err != nil {
		return p, invalidf("quietHours.timezone: %q is not an IANA time zone (e.g. Europe/Rome)", p.QuietHours.Timezone)
	}
	if p.QuietHours.Enabled {
		if _, ok := clock(p.QuietHours.Start); !ok {
			return p, invalidf("quietHours.start must be HH:MM")
		}
		if _, ok := clock(p.QuietHours.End); !ok {
			return p, invalidf("quietHours.end must be HH:MM")
		}
	}
	data, _ := json.Marshal(p)
	return p, s.st.PutRecord(ctx, &store.Record{Kind: kindPrefs, ID: userID, Scope: ScopeUser, ScopeID: userID, Data: data})
}

func (s *Service) prefsOf(ctx context.Context, userIDs []string) (map[string]NotificationPrefs, error) {
	out := make(map[string]NotificationPrefs, len(userIDs))
	for _, id := range userIDs {
		out[id] = defaultPrefs()
	}
	recs, err := s.allRecords(ctx, store.RecordFilter{Kind: kindPrefs, Scope: ScopeUser, ScopeIDs: userIDs})
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		p := defaultPrefs()
		if json.Unmarshal(r.Data, &p) == nil {
			out[r.ScopeID] = p
		}
	}
	return out, nil
}
