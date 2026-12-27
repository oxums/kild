package chatops

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
)

// Identity links one chat user of one instance to one Kild user (record
// chat.identity, id instance|chat user id: one link per chat user).
type Identity struct {
	ID           string    `json:"id" doc:"instance|chat user id."`
	Instance     string    `json:"instance" doc:"The chat/* component instance."`
	Platform     string    `json:"platform" enum:"discord,slack,fake"`
	ChatUserID   string    `json:"chatUserId"`
	ChatUserName string    `json:"chatUserName"`
	TeamID       string    `json:"teamId,omitempty" doc:"Discord server or Slack workspace."`
	TeamName     string    `json:"teamName,omitempty"`
	UserID       string    `json:"userId" doc:"The Kild user."`
	UserName     string    `json:"userName,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
}

// linkReq is a waiting link command (record chat.linkreq, id the token's sha256).
type linkReq struct {
	Instance     string    `json:"instance"`
	Platform     string    `json:"platform"`
	ChatUserID   string    `json:"chatUserId"`
	ChatUserName string    `json:"chatUserName"`
	TeamID       string    `json:"teamId,omitempty"`
	TeamName     string    `json:"teamName,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt"`
	// CommandPrefix is how the link command was typed.
	CommandPrefix string `json:"commandPrefix,omitempty"`
}

// LinkView is what the confirmation page shows: who asks, from where.
type LinkView struct {
	Platform     string    `json:"platform" enum:"discord,slack,fake"`
	Instance     string    `json:"instance"`
	ChatUserID   string    `json:"chatUserId"`
	ChatUserName string    `json:"chatUserName"`
	TeamName     string    `json:"teamName,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt"`
	// CommandPrefix is how commands are typed on its platform.
	CommandPrefix string `json:"commandPrefix" doc:"What people type before a command's name there: / on Discord, /kild- on Slack."`
}

// LinkCommand names the link command where the platform is not known.
const LinkCommand = "the link command (/link on Discord, /kild-link on Slack)"

// Errors the API maps to problems.
var (
	ErrLinkGone      = errors.New("this link expired or was already used: run " + LinkCommand + " in chat again for a new one")
	ErrAlreadyLinked = errors.New("already linked")
	ErrUnlinked      = errors.New("not linked")
)

func identityID(instance, chatUser string) string { return key(instance, chatUser) }

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func decodeIdentity(r *store.Record) (*Identity, error) {
	var id Identity
	if err := json.Unmarshal(r.Data, &id); err != nil {
		return nil, err
	}
	id.ID, id.CreatedAt = r.ID, r.CreatedAt
	return &id, nil
}

// Linked returns the identity of a chat user and its Kild user, or ErrUnlinked.
func (s *Service) Linked(ctx context.Context, instance, chatUser string) (*Identity, *domain.User, error) {
	r, err := s.Store.GetRecord(ctx, KindIdentity, identityID(instance, chatUser))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, ErrUnlinked
	}
	if err != nil {
		return nil, nil, err
	}
	id, err := decodeIdentity(r)
	if err != nil {
		return nil, nil, err
	}
	u, err := s.Store.GetUser(ctx, id.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return id, nil, ErrUnlinked // the Kild user was deleted: the link means nothing
	}
	return id, u, err
}

// startLink makes a one-time link for a chat user (edge case 8: refused while linked).
func (s *Service) startLink(ctx context.Context, instance, platform string, in *chatv1.Interaction) (*chatv1.Message, error) {
	prefix := s.prefix(ctx, instance, in)
	if id, u, err := s.Linked(ctx, instance, in.UserId); err == nil {
		return &chatv1.Message{Title: "Already linked", Severity: "warning",
			Text: fmt.Sprintf("This %s account is linked to the Kild account %s (%s). One chat account links to one Kild account: run %sunlink first, then %slink again.", platformName(platform), u.Name, u.Email, prefix, prefix)}, nil
	} else if !errors.Is(err, ErrUnlinked) {
		return nil, err
	} else if id != nil { // its Kild user was deleted: drop the dead link
		_ = s.Store.DeleteRecord(ctx, KindIdentity, id.ID)
	}
	base := s.PublicURL()
	if base == "" {
		return needsPublicURL(), nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	life := SetLinkLifetime.Get(s.Config, config.Instance)
	req := linkReq{Instance: instance, Platform: platform, ChatUserID: in.UserId, ChatUserName: in.UserName, TeamID: in.TeamId, TeamName: in.TeamName,
		ExpiresAt: s.Now().UTC().Add(life), CommandPrefix: prefix}
	if err := s.Store.PutRecord(ctx, &store.Record{Kind: KindLinkReq, ID: hashToken(token), Data: jsonRaw(req)}); err != nil {
		return nil, err
	}
	link := base + "/chat/link?token=" + url.QueryEscape(token)
	return &chatv1.Message{Title: "Link your Kild account", Severity: "info",
		Text: fmt.Sprintf("Open the link below, sign in to Kild and confirm. It works once, for %s, and only you can see this message.\nAfter that, Kild's commands run as your Kild account and can do exactly what it may do.", life.Round(time.Second)),
		Link: link, LinkLabel: "Link my account"}, nil
}

// needsPublicURL is the answer when server.public_url is unset (edge case 13).
func needsPublicURL() *chatv1.Message {
	return &chatv1.Message{Title: "Kild has no public address", Severity: "warning",
		Text: "Links to Kild need server.public_url, which is not set, so there is nothing to open from chat. " +
			"An admin sets it in Settings › Server › Public URL, or runs: kild config set server.public_url https://kild.example.com"}
}

// ViewLink shows a waiting link request for the confirmation page; it binds nothing (edge case 17).
func (s *Service) ViewLink(ctx context.Context, token string) (*LinkView, error) {
	req, err := s.linkReq(ctx, s.Store, token)
	if err != nil {
		return nil, err
	}
	return &LinkView{Platform: req.Platform, Instance: req.Instance, ChatUserID: req.ChatUserID, ChatUserName: req.ChatUserName, TeamName: req.TeamName, ExpiresAt: req.ExpiresAt,
		CommandPrefix: cmp.Or(req.CommandPrefix, s.prefix(ctx, req.Instance, nil))}, nil
}

func (s *Service) linkReq(ctx context.Context, ops store.Ops, token string) (*linkReq, error) {
	if token == "" {
		return nil, ErrLinkGone
	}
	r, err := ops.GetRecord(ctx, KindLinkReq, hashToken(token))
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrLinkGone
	}
	if err != nil {
		return nil, err
	}
	var req linkReq
	if err := json.Unmarshal(r.Data, &req); err != nil {
		return nil, err
	}
	if !s.Now().Before(req.ExpiresAt) {
		return nil, ErrLinkGone
	}
	return &req, nil
}

// ConfirmLink binds the waiting request to u, the signed-in user, and only
// then (edge case 17). One use: the request is deleted in the same
// transaction. A chat user already linked is refused (edge case 8).
func (s *Service) ConfirmLink(ctx context.Context, u *domain.User, token string) (*Identity, error) {
	var out *Identity
	err := s.Store.Tx(ctx, func(tx store.Tx) error {
		req, err := s.linkReq(ctx, tx, token)
		if err != nil {
			return err
		}
		id := identityID(req.Instance, req.ChatUserID)
		if r, err := tx.GetRecord(ctx, KindIdentity, id); err == nil {
			have, _ := decodeIdentity(r)
			if have != nil && have.UserID != u.ID {
				return fmt.Errorf("%w: this chat account is linked to another Kild account; it must run the unlink command in chat first", ErrAlreadyLinked)
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		out = &Identity{ID: id, Instance: req.Instance, Platform: req.Platform, ChatUserID: req.ChatUserID, ChatUserName: req.ChatUserName,
			TeamID: req.TeamID, TeamName: req.TeamName, UserID: u.ID, UserName: u.Name}
		rec := &store.Record{Kind: KindIdentity, ID: id, Scope: "user", ScopeID: u.ID, Data: jsonRaw(out)}
		if err := tx.PutRecord(ctx, rec); err != nil {
			return err
		}
		out.CreatedAt = rec.CreatedAt
		if err := tx.DeleteRecord(ctx, KindLinkReq, hashToken(token)); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{Action: "chat.link", TargetKind: "chat_identity", TargetID: id, TargetName: req.ChatUserName,
			Meta: map[string]any{"platform": req.Platform, "instance": req.Instance, "team": req.TeamName}})
	})
	if err != nil {
		return nil, err
	}
	if s.Notify != nil {
		_ = s.Notify.Send(context.WithoutCancel(ctx), notify.Notification{Event: "chat.linked", Severity: notify.Info, UserIDs: []string{u.ID},
			Title: platformName(out.Platform) + " account " + out.ChatUserName + " linked",
			Body:  "Kild commands from this chat account now run as you. If this was not you, unlink it in Settings › Chat.",
			Link:  "/settings?section=Chat"})
	}
	return out, nil
}

// Links lists identities: one user's ("" for every user, admins only).
func (s *Service) Links(ctx context.Context, userID string) ([]*Identity, error) {
	f := store.RecordFilter{Kind: KindIdentity}
	if userID != "" {
		f.Scope, f.ScopeIDs = "user", []string{userID}
	}
	out := []*Identity{}
	p := store.Page{Limit: 500}
	for {
		l, err := s.Store.ListRecords(ctx, f, p)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			if id, err := decodeIdentity(r); err == nil {
				out = append(out, id)
			}
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

// Identity reads one link.
func (s *Service) Identity(ctx context.Context, id string) (*Identity, error) {
	r, err := s.Store.GetRecord(ctx, KindIdentity, id)
	if err != nil {
		return nil, err
	}
	return decodeIdentity(r)
}

// Unlink deletes a link (the caller checked who may).
func (s *Service) Unlink(ctx context.Context, id *Identity) error {
	return s.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, KindIdentity, id.ID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{Action: "chat.unlink", TargetKind: "chat_identity", TargetID: id.ID, TargetName: id.ChatUserName,
			Meta: map[string]any{"platform": id.Platform, "instance": id.Instance, "userId": id.UserID}})
	})
}

func platformName(p string) string {
	switch p {
	case "discord":
		return "Discord"
	case "slack":
		return "Slack"
	}
	return "Chat"
}
