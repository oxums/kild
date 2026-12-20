package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// NotificationChannel types.
const (
	TypeEmail   = "email"
	TypeSlack   = "slack"
	TypeDiscord = "discord"
	TypeWebhook = "webhook"
	TypeInapp   = "inapp"
	TypeChat    = "chat" // a chat/* bot posting in one channel (core/chatops, D209, D259)
)

// ChannelTypes lists the types in picker order.
var ChannelTypes = []string{TypeEmail, TypeSlack, TypeDiscord, TypeWebhook, TypeInapp, TypeChat}

// NotificationChannel scopes: a person's own rules, or a project's team rules.
const (
	ScopeUser    = "user"
	ScopeProject = "project"
)

const (
	kindChannel = "notify.channel"
	kindInbox   = "notify.inbox"
	kindDedup   = "notify.dedup"
	kindPrefs   = "notify.prefs"
)

// ErrInvalid wraps validation failures (the API answers 422 with the text).
var ErrInvalid = store.ErrInvalid

// NotificationChannel is where notifications go (record "notify.channel"). The view
// never carries the URL or the signing secret in clear.
type NotificationChannel struct {
	ID             string   `json:"id"`
	Scope          string   `json:"scope" enum:"user,project"`
	ScopeID        string   `json:"scopeId"`
	Name           string   `json:"name"`
	Type           string   `json:"type" enum:"email,slack,discord,webhook,inapp,chat"`
	Enabled        bool     `json:"enabled"`
	// Chat (D259): the bot of a chat/* instance posting in one channel.
	ChatInstance    string `json:"chatInstance,omitempty" doc:"Chat: the chat/* component instance whose bot posts."`
	ChatChannel     string `json:"chatChannel,omitempty" doc:"Chat: the platform's channel id (Discord channel id, Slack C… id)."`
	ChatChannelName string `json:"chatChannelName,omitempty" doc:"Chat: the channel's name, for people."`
	ChatDeployments bool   `json:"chatDeployments,omitempty" doc:"Chat: each deployment is one message edited in place from start to end, with Approve, Reject, Roll back and View logs (deployment.* notifications are then not posted again)."`
	Emails         []string `json:"emails,omitempty" doc:"Email: recipients. Empty on a personal channel: your own address."`
	URL            string   `json:"url,omitempty" doc:"Slack, Discord, webhook: the address, masked (it works as a password)."`
	Events         []string `json:"events" doc:"Event patterns: *, alert.*, deployment.failed."`
	MinSeverity    Severity `json:"minSeverity" enum:"info,warning,critical"`
	ProjectIDs     []string `json:"projectIds,omitempty" doc:"Personal channels: only these projects (empty: every project you can read, and instance notices)."`
	EnvironmentIDs []string `json:"environmentIds,omitempty" doc:"Only these environments (empty: all)."`
	// Health, updated after every delivery.
	LastSuccessAt *time.Time `json:"lastSuccessAt,omitempty"`
	LastErrorAt   *time.Time `json:"lastErrorAt,omitempty"`
	LastError     string     `json:"lastError,omitempty" doc:"What happened, why, and how to fix it."`
	Failures      int        `json:"failures" doc:"Failed deliveries in a row."`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`

	Sealed string `json:"-"` // secrets.Seal of channelSecret
}

// NotificationChannelCreated is a new channel; Secret is the webhook signing secret, shown once.
type NotificationChannelCreated struct {
	NotificationChannel
	Secret string `json:"secret,omitempty" doc:"Webhook channels: the whsec_ signing secret (Standard Webhooks). Shown only now."`
}

// channelSecret is sealed at rest.
type channelSecret struct {
	URL    string `json:"url,omitempty"`
	Secret string `json:"secret,omitempty"`
}

// stored is the record's JSON: the view plus the sealed blob.
type stored struct {
	NotificationChannel
	Sealed string `json:"sealed,omitempty"`
}

// NotificationChannelInput creates a channel; on update nil fields keep their value and an
// empty URL keeps the stored one.
type NotificationChannelInput struct {
	Name           *string   `json:"name,omitempty" maxLength:"100"`
	Type           *string   `json:"type,omitempty" enum:"email,slack,discord,webhook,inapp,chat"`
	Enabled        *bool     `json:"enabled,omitempty"`
	Emails         *[]string `json:"emails,omitempty" maxItems:"50"`
	URL            *string   `json:"url,omitempty" maxLength:"2000" doc:"Slack or Discord incoming-webhook address, or your webhook endpoint. Empty on update: keep."`
	Events         *[]string `json:"events,omitempty" maxItems:"200" doc:"Default [\"*\"]."`
	MinSeverity    *Severity `json:"minSeverity,omitempty" enum:"info,warning,critical" doc:"Default warning."`
	ProjectIDs     *[]string `json:"projectIds,omitempty" maxItems:"500"`
	EnvironmentIDs *[]string `json:"environmentIds,omitempty" maxItems:"500"`
	// Chat (D259).
	ChatInstance    *string `json:"chatInstance,omitempty" maxLength:"200" doc:"Chat: the chat/* component instance whose bot posts."`
	ChatChannel     *string `json:"chatChannel,omitempty" maxLength:"200" doc:"Chat: the platform's channel id."`
	ChatChannelName *string `json:"chatChannelName,omitempty" maxLength:"200"`
	ChatDeployments *bool   `json:"chatDeployments,omitempty"`
}

func invalidf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// apply merges in into c and validates. url is the new plain URL ("" = unchanged).
func (in NotificationChannelInput) apply(c *NotificationChannel, allowHTTP bool) (url string, err error) {
	if in.Name != nil {
		c.Name = strings.TrimSpace(*in.Name)
	}
	if in.Type != nil {
		c.Type = *in.Type
	}
	if in.Enabled != nil {
		c.Enabled = *in.Enabled
	}
	if in.Emails != nil {
		c.Emails = nil
		for _, e := range *in.Emails {
			if e = strings.TrimSpace(e); e == "" {
				continue
			}
			a, err := mail.ParseAddress(e)
			if err != nil {
				return "", invalidf("%q is not an email address", e)
			}
			if !slices.Contains(c.Emails, a.Address) {
				c.Emails = append(c.Emails, a.Address)
			}
		}
	}
	if in.Events != nil {
		c.Events = nil
		for _, p := range *in.Events {
			if p = strings.TrimSpace(p); p != "" && !slices.Contains(c.Events, p) {
				c.Events = append(c.Events, p)
			}
		}
	}
	if in.MinSeverity != nil {
		c.MinSeverity = *in.MinSeverity
	}
	if in.ProjectIDs != nil {
		c.ProjectIDs = slices.Compact(slices.Sorted(slices.Values(*in.ProjectIDs)))
	}
	if in.EnvironmentIDs != nil {
		c.EnvironmentIDs = slices.Compact(slices.Sorted(slices.Values(*in.EnvironmentIDs)))
	}
	for _, f := range []struct {
		in  *string
		out *string
	}{{in.ChatInstance, &c.ChatInstance}, {in.ChatChannel, &c.ChatChannel}, {in.ChatChannelName, &c.ChatChannelName}} {
		if f.in != nil {
			*f.out = strings.TrimSpace(*f.in)
		}
	}
	if in.ChatDeployments != nil {
		c.ChatDeployments = *in.ChatDeployments
	}
	if len(c.Events) == 0 {
		c.Events = []string{"*"}
	}
	if c.MinSeverity == "" {
		c.MinSeverity = Warning
	}
	switch {
	case c.Name == "":
		return "", invalidf("give the channel a name, e.g. \"#ops on Slack\"")
	case !slices.Contains(ChannelTypes, c.Type):
		return "", invalidf("type must be one of %s", strings.Join(ChannelTypes, ", "))
	case !slices.Contains([]Severity{Info, Warning, Critical}, c.MinSeverity):
		return "", invalidf("minSeverity must be info, warning or critical")
	case c.Scope == ScopeProject && len(c.ProjectIDs) > 0:
		return "", invalidf("projectIds is for personal channels; a project channel only gets its own project's notifications")
	case c.Scope == ScopeProject && c.Type == TypeEmail && len(c.Emails) == 0:
		return "", invalidf("a project email channel needs at least one address in emails")
	case c.Type == TypeChat && (c.ChatInstance == "" || c.ChatChannel == ""):
		return "", invalidf("a chat channel needs chatInstance (the chat/* instance) and chatChannel (the channel id): pick them in the project's Notifications settings, under Chat")
	}
	for _, p := range c.Events {
		if !validPattern(p) {
			return "", invalidf("event pattern %q matches nothing: use *, a group like alert.*, or an event from GET /v1/notifications/events", p)
		}
	}
	if in.URL != nil && strings.TrimSpace(*in.URL) != "" {
		url = strings.TrimSpace(*in.URL)
		if err := checkChannelURL(c.Type, url, allowHTTP); err != nil {
			return "", err
		}
	}
	return url, nil
}

func validPattern(p string) bool {
	if p == "*" {
		return true
	}
	for _, t := range Events() {
		if Match(p, t.Name) {
			return true
		}
	}
	return false
}

func checkChannelURL(typ, raw string, allowHTTP bool) error {
	if _, err := outbound.CheckURL(raw, allowHTTP); err != nil {
		if strings.Contains(err.Error(), "webhooks.allow_http") {
			err = errors.New("plain http is refused; use https:// or turn on notify.allow_http")
		}
		return invalidf("url: %v", err)
	}
	// Any host: Mattermost and Rocket.Chat accept Slack's format, and Discord-compatible servers exist.
	if typ == TypeEmail || typ == TypeInapp || typ == TypeChat {
		return invalidf("url: %s channels have no URL", typ)
	}
	return nil
}

// maskURL shows the host and the last 4 characters.
func maskURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := outbound.CheckURL(raw, true)
	if err != nil {
		return "…"
	}
	tail := raw[max(len(raw)-4, 0):]
	return u.Scheme + "://" + u.Host + "/…" + tail
}

func needsURL(typ string) bool { return typ == TypeSlack || typ == TypeDiscord || typ == TypeWebhook }

// sealScope: project channels use the project's data key, personal ones the instance key.
func (c *NotificationChannel) sealScope() secrets.Scope {
	if c.Scope == ScopeProject {
		return secrets.Project(c.ScopeID)
	}
	return secrets.Instance
}

func (c *NotificationChannel) sealAD() string { return kindChannel + "/" + c.ID }

func (s *Service) seal(ctx context.Context, ks secrets.KeyStore, c *NotificationChannel, sec channelSecret) error {
	raw, _ := json.Marshal(sec)
	sealed, err := s.st.Sealer().Seal(ctx, ks, c.sealScope(), c.sealAD(), raw)
	if err != nil {
		return fmt.Errorf("sealing the channel's address: %w", err)
	}
	c.Sealed = sealed
	return nil
}

func (s *Service) open(ctx context.Context, c *NotificationChannel) (channelSecret, error) {
	var sec channelSecret
	if c.Sealed == "" {
		return sec, nil
	}
	raw, err := s.st.Sealer().Open(ctx, s.st, c.sealAD(), c.Sealed)
	if err != nil {
		return sec, fmt.Errorf("could not decrypt the channel's address (was the master key replaced?): %w", err)
	}
	return sec, json.Unmarshal(raw, &sec)
}

func toRecord(c *NotificationChannel) (*store.Record, error) {
	data, err := json.Marshal(stored{NotificationChannel: *c, Sealed: c.Sealed})
	return &store.Record{Kind: kindChannel, ID: c.ID, Scope: c.Scope, ScopeID: c.ScopeID, Data: data, CreatedAt: c.CreatedAt}, err
}

func fromRecord(r *store.Record) (*NotificationChannel, error) {
	var x stored
	if err := json.Unmarshal(r.Data, &x); err != nil {
		return nil, err
	}
	c := x.NotificationChannel
	c.ID, c.Scope, c.ScopeID, c.Sealed = r.ID, r.Scope, r.ScopeID, x.Sealed
	c.CreatedAt, c.UpdatedAt = r.CreatedAt, r.UpdatedAt
	return &c, nil
}

// ---- CRUD (callers check permissions) ----

// Channels lists a scope's channels (scope user or project).
func (s *Service) Channels(ctx context.Context, scope, scopeID string) ([]*NotificationChannel, error) {
	recs, err := s.allRecords(ctx, store.RecordFilter{Kind: kindChannel, Scope: scope, ScopeIDs: []string{scopeID}})
	if err != nil {
		return nil, err
	}
	out := make([]*NotificationChannel, 0, len(recs))
	for _, r := range recs {
		if c, err := fromRecord(r); err == nil {
			out = append(out, c)
		}
	}
	return out, nil
}

// NotificationChannel returns one channel.
func (s *Service) Channel(ctx context.Context, id string) (*NotificationChannel, error) {
	r, err := s.st.GetRecord(ctx, kindChannel, id)
	if err != nil {
		return nil, err
	}
	return fromRecord(r)
}

// CreateChannel validates and stores a channel. Webhook channels get a signing secret, returned once.
func (s *Service) CreateChannel(ctx context.Context, scope, scopeID string, in NotificationChannelInput) (*NotificationChannelCreated, error) {
	c := &NotificationChannel{ID: domain.NewID("nch"), Scope: scope, ScopeID: scopeID, Enabled: true}
	url, err := in.apply(c, setAllowHTTP.Get(s.cfg, config.Instance))
	if err != nil {
		return nil, err
	}
	if needsURL(c.Type) && url == "" {
		return nil, invalidf("url: a %s channel needs its address", c.Type)
	}
	out := &NotificationChannelCreated{}
	sec := channelSecret{URL: url}
	if c.Type == TypeWebhook {
		sec.Secret = outbound.NewSecret()
		out.Secret = sec.Secret
	}
	c.URL = maskURL(url)
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		existing, err := tx.ListRecords(ctx, store.RecordFilter{Kind: kindChannel, Scope: scope, ScopeIDs: []string{scopeID}}, store.Page{Limit: setMaxChannels.Get(s.cfg, config.Instance)})
		if err != nil {
			return err
		}
		if max := setMaxChannels.Get(s.cfg, config.Instance); len(existing.Items) >= max {
			return invalidf("this %s already has %d channels, the most allowed (notify.channels.max); delete one first", scope, max)
		}
		if needsURL(c.Type) {
			if err := s.seal(ctx, tx, c, sec); err != nil {
				return err
			}
		}
		r, err := toRecord(c)
		if err != nil {
			return err
		}
		if err := tx.PutRecord(ctx, r); err != nil {
			return err
		}
		c.CreatedAt, c.UpdatedAt = r.CreatedAt, r.UpdatedAt
		return nil
	})
	if err != nil {
		return nil, err
	}
	out.NotificationChannel = *c
	return out, nil
}

// UpdateChannel applies a partial update.
func (s *Service) UpdateChannel(ctx context.Context, id string, in NotificationChannelInput) (*NotificationChannel, error) {
	if in.Type != nil {
		return nil, invalidf("a channel's type cannot change; create a new channel instead")
	}
	var out *NotificationChannel
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		r, err := tx.GetRecord(ctx, kindChannel, id)
		if err != nil {
			return err
		}
		c, err := fromRecord(r)
		if err != nil {
			return err
		}
		url, err := in.apply(c, setAllowHTTP.Get(s.cfg, config.Instance))
		if err != nil {
			return err
		}
		if url != "" {
			sec, err := s.open(ctx, c)
			if err != nil {
				return err
			}
			sec.URL = url
			if err := s.seal(ctx, tx, c, sec); err != nil {
				return err
			}
			c.URL = maskURL(url)
		}
		if in.Enabled != nil && *in.Enabled {
			c.Failures = 0 // re-enabling starts a fresh streak
		}
		nr, err := toRecord(c)
		if err != nil {
			return err
		}
		if err := tx.PutRecord(ctx, nr); err != nil {
			return err
		}
		c.UpdatedAt = nr.UpdatedAt
		out = c
		return nil
	})
	return out, err
}

// DeleteChannel deletes a channel. Queued deliveries to it are dropped when they run.
func (s *Service) DeleteChannel(ctx context.Context, id string) error {
	return s.st.DeleteRecord(ctx, kindChannel, id)
}

// recordHealth stores a delivery outcome on the channel.
func (s *Service) recordHealth(ctx context.Context, id string, derr error) {
	ctx = context.WithoutCancel(ctx)
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		r, err := tx.GetRecord(ctx, kindChannel, id)
		if err != nil {
			return err
		}
		c, err := fromRecord(r)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if derr == nil {
			c.LastSuccessAt, c.Failures = &now, 0
		} else {
			c.LastErrorAt, c.LastError = &now, derr.Error()
			c.Failures++
		}
		nr, err := toRecord(c)
		if err != nil {
			return err
		}
		return tx.PutRecord(ctx, nr)
	})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Warn("could not record channel health", "channel", id, "err", err)
	}
}

// allRecords reads every page of a record list.
func (s *Service) allRecords(ctx context.Context, f store.RecordFilter) ([]*store.Record, error) {
	var out []*store.Record
	p := store.Page{Limit: 100_000}
	for {
		l, err := s.st.ListRecords(ctx, f, p)
		if err != nil {
			return nil, err
		}
		out = append(out, l.Items...)
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

// ChatChannels lists every channel of type chat, any scope (core/chatops:
// which projects a chat channel serves).
func (s *Service) ChatChannels(ctx context.Context) ([]*NotificationChannel, error) {
	recs, err := s.allRecords(ctx, store.RecordFilter{Kind: kindChannel})
	if err != nil {
		return nil, err
	}
	out := []*NotificationChannel{}
	for _, r := range recs {
		if c, err := fromRecord(r); err == nil && c.Type == TypeChat {
			out = append(out, c)
		}
	}
	return out, nil
}
