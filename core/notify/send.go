package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
)

// Live event kinds on the user topic (domain.TopicUser).
const (
	EvInboxCreated = "notification.created" // payload: InboxItem
	EvInboxChanged = "notification.changed" // payload: {"unread": n}
)

const (
	maxTitle = 200
	maxBody  = 4000
)

// delivery is the job payload of one external delivery.
type delivery struct {
	ChannelID string       `json:"channelId"`
	MsgID     string       `json:"msgId"`        // stable across retries: receivers dedupe on it
	To        []string     `json:"to,omitempty"` // email recipients resolved at send time
	N         Notification `json:"n"`
}

// Send routes n to every matching channel and inbox. It returns once the
// in-app entries are stored and external deliveries are queued; delivery
// itself is retried in the background.
func (s *Service) Send(ctx context.Context, n Notification) error {
	_, err := s.SendResult(ctx, n)
	return err
}

// SendResult is Send that also says whether n was dropped as a duplicate.
func (s *Service) SendResult(ctx context.Context, n Notification) (deduped bool, err error) {
	if err := s.normalize(&n); err != nil {
		return false, err
	}
	if s.redact != nil {
		mask, err := s.redact(ctx, n.ProjectID)
		if err != nil {
			return false, fmt.Errorf("notify: preparing redaction: %w", err)
		}
		redactNotification(&n, mask)
	}
	plan, err := s.route(ctx, &n)
	if err != nil {
		return false, err
	}
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		if n.DedupKey != "" {
			dup, err := s.markDedup(ctx, tx, n)
			if err != nil || dup {
				deduped = dup
				return err
			}
		}
		if topic := outboxTopic(n); topic != "" {
			if err := tx.Emit(store.NewEvent(ctx, topic, n.Event, n.ResourceID, n)); err != nil {
				return err
			}
		}
		for _, uid := range plan.inbox {
			item := inboxFrom(n)
			r := item.record(uid)
			if err := tx.PutRecord(ctx, r); err != nil {
				return err
			}
			item.ID, item.CreatedAt = r.ID, r.CreatedAt
			if err := tx.Emit(store.NewEvent(ctx, domain.TopicUser(uid), EvInboxCreated, item.ID, item)); err != nil {
				return err
			}
		}
		if s.jobs == nil {
			return nil
		}
		for _, d := range plan.deliveries {
			opts := []jobs.Option{jobs.MaxAttempts(setMaxAttempts.Get(s.cfg, config.Instance))}
			if !d.at.IsZero() {
				opts = append(opts, jobs.At(d.at))
			}
			if _, err := jobs.Enqueue(ctx, tx, s.cfg, jobDeliver, d.delivery, opts...); err != nil {
				return err
			}
		}
		return nil
	})
	return deduped, err
}

// normalize validates n and fills defaults. Internal senders get lenient
// treatment (long text is cut, not refused) so a notice is never lost to a typo.
func (s *Service) normalize(n *Notification) error {
	t, ok := LookupEvent(n.Event)
	if !ok {
		return invalidf("unknown notification event %q: register it with notify.RegisterEvent or pick one from GET /v1/notifications/events", n.Event)
	}
	if n.Severity == "" {
		n.Severity = t.Severity
	}
	if !slices.Contains([]Severity{Info, Warning, Critical}, n.Severity) {
		return invalidf("severity must be info, warning or critical (got %q)", n.Severity)
	}
	n.Title = strings.Join(strings.Fields(n.Title), " ") // one line
	if n.Title == "" {
		n.Title = t.Title
	}
	n.Title, n.Body = truncate(n.Title, maxTitle), truncate(strings.TrimSpace(n.Body), maxBody)
	if n.Link != "" && !strings.HasPrefix(n.Link, "/") && !strings.HasPrefix(n.Link, "https://") && !strings.HasPrefix(n.Link, "http://") {
		return invalidf("link must be a dashboard path (/p/…) or an http(s) address (got %q)", n.Link)
	}
	if len(n.Data) > 0 && !json.Valid(n.Data) {
		return invalidf("data must be JSON")
	}
	if n.Time.IsZero() {
		n.Time = time.Now().UTC()
	}
	return nil
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

func redactNotification(n *Notification, mask func(string) string) {
	n.Title, n.Body = mask(n.Title), mask(n.Body)
	if len(n.Fields) > 0 {
		f := make(map[string]string, len(n.Fields))
		for k, v := range n.Fields {
			f[k] = mask(v)
		}
		n.Fields = f
	}
	if len(n.Data) > 0 {
		if d := mask(string(n.Data)); d != string(n.Data) {
			if json.Valid([]byte(d)) {
				n.Data = json.RawMessage(d)
			} else {
				n.Data = nil // masking broke the JSON: drop it rather than leak
			}
		}
	}
}

// outboxTopic: project notifications go on the project topic (webhooks read
// them there); instance notices for admins on the instance topic; personal
// instance notices (UserIDs set) only reach their users' inboxes.
func outboxTopic(n Notification) string {
	switch {
	case n.ProjectID != "":
		return domain.TopicProject(n.ProjectID)
	case len(n.UserIDs) == 0:
		return domain.TopicInstance
	}
	return ""
}

func dedupID(n Notification) string {
	h := sha256.Sum256([]byte(n.ProjectID + "\x00" + n.Event + "\x00" + n.DedupKey))
	return "dd_" + hex.EncodeToString(h[:16])
}

// markDedup reports whether n was sent within the window, else marks it sent.
func (s *Service) markDedup(ctx context.Context, tx store.Tx, n Notification) (bool, error) {
	window := setDedupWindow.Get(s.cfg, config.Instance)
	id := dedupID(n)
	r, err := tx.GetRecord(ctx, kindDedup, id)
	switch {
	case err == nil && time.Since(r.CreatedAt) < window:
		return true, nil
	case err == nil:
		if err := tx.DeleteRecord(ctx, kindDedup, id); err != nil { // a fresh created_at starts the next window
			return false, err
		}
	case !errors.Is(err, store.ErrNotFound):
		return false, err
	}
	return false, tx.PutRecord(ctx, &store.Record{Kind: kindDedup, ID: id, Data: json.RawMessage(`{}`)})
}

// ---- routing ----

type plannedDelivery struct {
	delivery
	at time.Time // quiet hours: deliver later
}

type plan struct {
	inbox      []string // user ids
	deliveries []plannedDelivery
}

// route decides who gets n, in a fixed number of queries: the project, its
// workspace and project memberships, the users, every candidate channel and
// preference in one list each.
func (s *Service) route(ctx context.Context, n *Notification) (*plan, error) {
	readers, err := s.recipients(ctx, n)
	if err != nil {
		return nil, err
	}
	users, err := s.st.GetUsers(ctx, slices.Collect(maps.Keys(readers)))
	if err != nil {
		return nil, err
	}
	for id, u := range users {
		if u.DisabledAt != nil {
			delete(users, id)
		}
	}
	ids := slices.Sorted(maps.Keys(users))
	scopeIDs := ids
	if n.ProjectID != "" {
		scopeIDs = append(slices.Clone(ids), n.ProjectID)
	}
	var chans []*NotificationChannel
	var prefs map[string]NotificationPrefs
	if len(scopeIDs) > 0 {
		recs, err := s.allRecords(ctx, store.RecordFilter{Kind: kindChannel, ScopeIDs: scopeIDs})
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if c, err := fromRecord(r); err == nil {
				chans = append(chans, c)
			}
		}
		if prefs, err = s.prefsOf(ctx, ids); err != nil {
			return nil, err
		}
	}

	explicit := map[string]bool{}
	for _, id := range n.UserIDs {
		explicit[id] = true
	}
	defaultMin := Severity(setInappDefault.Get(s.cfg, config.Instance))
	now := time.Now()
	out := &plan{}
	inbox := map[string]bool{}
	hasInapp, wantsInapp := map[string]bool{}, map[string]bool{}
	teamInapp := false
	for _, c := range chans {
		switch {
		case c.Scope == ScopeProject && c.ScopeID == n.ProjectID && n.ProjectID != "":
			if !c.matches(n) {
				continue
			}
			if c.Type == TypeInapp {
				teamInapp = true // a team rule: every reader gets it in the inbox
				continue
			}
			out.deliveries = append(out.deliveries, plannedDelivery{delivery: delivery{ChannelID: c.ID, MsgID: domain.NewID("msg"), To: c.Emails, N: *n}})
		case c.Scope == ScopeUser && users[c.ScopeID] != nil:
			uid := c.ScopeID
			p := prefs[uid]
			if p.muted(n.Event) || n.Only && !explicit[uid] {
				continue
			}
			if c.Type == TypeInapp {
				hasInapp[uid] = true
				if c.matches(n) {
					wantsInapp[uid] = true
				}
				continue
			}
			if !c.matches(n) {
				continue
			}
			d := plannedDelivery{delivery: delivery{ChannelID: c.ID, MsgID: domain.NewID("msg"), To: c.Emails, N: *n}}
			if c.Type == TypeEmail && len(d.To) == 0 {
				d.To = []string{users[uid].Email}
			}
			if n.Severity != Critical {
				d.at = p.QuietHours.until(now)
			}
			out.deliveries = append(out.deliveries, d)
		}
	}
	for _, uid := range ids {
		if prefs[uid].muted(n.Event) {
			continue
		}
		if explicit[uid] || teamInapp || wantsInapp[uid] || !n.Only && !hasInapp[uid] && n.Severity.Rank() >= defaultMin.Rank() {
			inbox[uid] = true
		}
	}
	out.inbox = slices.Sorted(maps.Keys(inbox))
	return out, nil
}

// recipients is the set of users who may hear about n.
func (s *Service) recipients(ctx context.Context, n *Notification) (map[string]bool, error) {
	set := map[string]bool{}
	if n.ProjectID == "" {
		if len(n.UserIDs) > 0 { // a personal notice (token.expiring)
			for _, id := range n.UserIDs {
				set[id] = true
			}
			return set, nil
		}
		p := store.Page{Limit: 100_000}
		for { // instance admins
			l, err := s.st.ListUsers(ctx, p)
			if err != nil {
				return nil, err
			}
			for _, u := range l.Items {
				if u.Role == domain.InstanceOwner || u.Role == domain.InstanceAdmin {
					set[u.ID] = true
				}
			}
			if l.Next == "" {
				return set, nil
			}
			p.After = l.Next
		}
	}
	pr, err := s.st.GetProject(ctx, n.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("notify: project %s: %w", n.ProjectID, err)
	}
	if _, ok := n.Fields["Project"]; !ok && pr.Name != "" {
		f := maps.Clone(n.Fields)
		if f == nil {
			f = map[string]string{}
		}
		f["Project"] = pr.Name
		n.Fields = f
	}
	for _, f := range []store.MembershipFilter{
		{Scope: domain.MemberOfWorkspace, ScopeID: pr.WorkspaceID},
		{Scope: domain.MemberOfProject, ScopeID: pr.ID},
	} {
		ms, err := s.st.ListMemberships(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			set[m.UserID] = true // every workspace or project role may read the project
		}
	}
	// UserIDs outside the readers are dropped: a notice never reaches someone who may not see the project. Who manages the server may see all.
	var others []string
	for _, id := range n.UserIDs {
		if id != "" && !set[id] {
			others = append(others, id)
		}
	}
	if len(others) == 0 {
		return set, nil
	}
	us, err := s.st.GetUsers(ctx, others)
	for id, u := range us {
		if u.Role == domain.InstanceOwner || u.Role == domain.InstanceAdmin {
			set[id] = true
		}
	}
	return set, err
}

// matches applies a channel's filters to n.
func (c *NotificationChannel) matches(n *Notification) bool {
	if !c.Enabled || n.Severity.Rank() < c.MinSeverity.Rank() {
		return false
	}
	if len(c.ProjectIDs) > 0 && !slices.Contains(c.ProjectIDs, n.ProjectID) {
		return false
	}
	if len(c.EnvironmentIDs) > 0 && !slices.Contains(c.EnvironmentIDs, n.EnvironmentID) {
		return false
	}
	return slices.ContainsFunc(c.Events, func(p string) bool { return Match(p, n.Event) })
}
