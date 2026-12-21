package statuspage

// Subscriptions to the status page by email and webhook (D218, D284).
//
// Following Atlassian Statuspage's subscriptions and its abuse rules:
// double opt-in (a confirmation link, unconfirmed records purged after
// statuspage.confirm.lifetime), a webhook subscriber gives an email address
// too and confirms through it, the subscribe form answers the same words
// whether or not the address is known, and a subscriber that keeps failing
// is disabled (Statuspage quarantines a webhook after repeated failures).
// Every mail carries List-Unsubscribe and List-Unsubscribe-Post (RFC 8058);
// the unsubscribe URL works with one POST and shows a button on GET, so
// link scanners that prefetch never unsubscribe anyone.
//
// Tokens are "<subscriber id>.<64 hex>": the id finds the record, the secret
// (32 random bytes) is compared in constant time with its stored SHA-256.
// The list of subscribers is never served publicly.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/store"
)

// Record kinds.
const (
	SubscriberKind = "status.subscriber" // id sub_<hash of the address>, scope instance
	OutboxKind     = "status.outbox"     // id = incident id: the update being sent
)

// Subscriber is one subscription.
type Subscriber struct {
	ID             string    `json:"id"`
	Kind           string    `json:"kind" enum:"email,webhook"`
	Email          string    `json:"email" doc:"Where confirmation, failure notices and (kind email) updates go."`
	URL            string    `json:"url,omitempty" doc:"kind webhook: where updates are posted."`
	Confirmed      bool      `json:"confirmed"`
	Disabled       bool      `json:"disabled"`
	DisabledReason string    `json:"disabledReason,omitempty"`
	Failures       int       `json:"failures" doc:"Sends that failed in a row."`
	CreatedAt      time.Time `json:"createdAt"`
	ConfirmedAt    time.Time `json:"confirmedAt,omitzero"`
	LastSentAt     time.Time `json:"lastSentAt,omitzero"`

	ConfirmHash string `json:"confirmHash,omitempty"`
	// UsedConfirmHash lets the used link say "already confirmed", to its holder only.
	UsedConfirmHash string    `json:"usedConfirmHash,omitempty"`
	ConfirmExpires  time.Time `json:"confirmExpires,omitzero"`
	ConfirmSentAt   time.Time `json:"confirmSentAt,omitzero"`
	// UnsubToken is the whole token: every message must carry it.
	UnsubToken string `json:"unsubToken,omitempty"`
	// Secret signs webhook deliveries (Standard Webhooks); shown once on confirmation.
	Secret string `json:"secret,omitempty"`
}

// Records is the part of the store subscriptions use.
type Records interface {
	PutRecord(ctx context.Context, r *store.Record) error
	GetRecord(ctx context.Context, kind, id string) (*store.Record, error)
	ListRecords(ctx context.Context, f store.RecordFilter, p store.Page) (store.List[*store.Record], error)
	DeleteRecord(ctx context.Context, kind, id string) error
}

// Limits are the settings subscriptions follow (statuspage.subscribers.*).
type Limits struct {
	EmailOn, WebhookOn bool
	EmailConfigured    bool // notify.smtp.host is set
	Max                int
	ConfirmLifetime    time.Duration
	PerAddress         int           // subscribe attempts per client address per window
	Global             int           // subscribe attempts per window, all addresses
	Window             time.Duration // of the two above
	Resend             time.Duration // the least time between two confirmation mails to one address
}

// Errors the subscribe form answers with (the API maps them).
var (
	ErrRateLimited = errors.New("too many subscribe attempts")
	ErrFull        = errors.New("the status page has as many subscribers as it may have")
)

// OffError: a kind of subscription is off, with the fix.
type OffError struct{ What, Fix string }

func (e *OffError) Error() string { return e.What + ". " + e.Fix }

// InvalidError: the form's input is wrong, with what to change.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

// Sender sends what subscriptions send.
type Sender interface {
	// Confirm mails the confirmation link (and, for a webhook, says which URL).
	Confirm(ctx context.Context, sub *Subscriber, confirmToken string) error
}

// Subscriptions is the subscriber list and its fan-out. Fill the fields.
type Subscriptions struct {
	Records Records
	Limits  func() Limits
	Send    Sender
	Log     *slog.Logger
	Now     func() time.Time

	rl      rateLimiter
	countMu sync.Mutex
	count   int
	countAt time.Time
	wg      sync.WaitGroup
}

func (s *Subscriptions) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Subscriptions) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

// Wait waits for confirmation mails in flight (tests, shutdown).
func (s *Subscriptions) Wait() { s.wg.Wait() }

// SubscriberID is the record id of an address: one subscription per
// address and kind, so subscribing twice changes nothing.
func SubscriberID(kind, address string) string {
	sum := sha256.Sum256([]byte(kind + ":" + strings.ToLower(strings.TrimSpace(address))))
	return "sub_" + hex.EncodeToString(sum[:12])
}

func newSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func hashOf(secret string) string {
	s := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(s[:])
}

func splitToken(tok string) (id, secret string, ok bool) {
	id, secret, ok = strings.Cut(strings.TrimSpace(tok), ".")
	return id, secret, ok && strings.HasPrefix(id, "sub_") && len(secret) == 64
}

func (s *Subscriptions) get(ctx context.Context, id string) (*Subscriber, error) {
	r, err := s.Records.GetRecord(ctx, SubscriberKind, id)
	if err != nil {
		return nil, err
	}
	var sub Subscriber
	if err := json.Unmarshal(r.Data, &sub); err != nil {
		return nil, err
	}
	return &sub, nil
}

func (s *Subscriptions) put(ctx context.Context, sub *Subscriber) error {
	b, err := json.Marshal(sub)
	if err != nil {
		return err
	}
	return s.Records.PutRecord(ctx, &store.Record{Kind: SubscriberKind, ID: sub.ID, Scope: "instance", Data: b})
}

// Subscribe starts a subscription. Every outcome the visitor may see
// (new, already confirmed, waiting for confirmation) returns nil: the form
// answers "check your inbox" either way, and mail goes out in the
// background so timing does not tell either.
func (s *Subscriptions) Subscribe(ctx context.Context, kind, email, hook, client string) error {
	l := s.Limits()
	now := s.now()
	if !s.rl.allow(client, now, l) {
		return ErrRateLimited
	}
	switch kind {
	case "email":
		if !l.EmailOn {
			return &OffError{"Email subscriptions are off", "An admin turns them on in Settings › Status page › Subscriptions (statuspage.subscribers.email)."}
		}
	case "webhook":
		if !l.WebhookOn {
			return &OffError{"Webhook subscriptions are off", "An admin turns them on in Settings › Status page › Subscriptions (statuspage.subscribers.webhook)."}
		}
	default:
		return &InvalidError{"kind: use email or webhook"}
	}
	if !l.EmailConfigured {
		return &OffError{"Subscriptions need email, and this server cannot send it", "An admin sets notify.smtp.host (Settings › Notifications › Email), or runs kild config set notify.smtp.host smtp.example.com."}
	}
	addr, err := mail.ParseAddress(strings.TrimSpace(email))
	if err != nil || addr.Name != "" || len(addr.Address) > 254 || !strings.Contains(addr.Address[strings.LastIndexByte(addr.Address, '@')+1:], ".") {
		return &InvalidError{"Enter an email address like you@example.com."}
	}
	address := addr.Address
	if kind == "webhook" {
		address = strings.TrimSpace(hook)
	}
	if !s.room(ctx, l) {
		return ErrFull
	}
	id := SubscriberID(kind, address)
	sub, err := s.get(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		sub = &Subscriber{ID: id, Kind: kind, Email: addr.Address, CreatedAt: now.UTC()}
		if kind == "webhook" {
			sub.URL = address
		}
		s.countMu.Lock()
		s.count++
		s.countMu.Unlock()
	case err != nil:
		return err
	case sub.Confirmed && !sub.Disabled:
		return nil // nothing to do, and the same answer
	case !sub.ConfirmSentAt.IsZero() && now.Sub(sub.ConfirmSentAt) < l.Resend:
		return nil // a confirmation is on its way: do not mail-bomb the address
	}
	sec := newSecret()
	tok := id + "." + sec
	sub.Email = addr.Address
	sub.Confirmed, sub.Disabled, sub.DisabledReason, sub.Failures = false, false, "", 0
	sub.ConfirmHash, sub.UsedConfirmHash = hashOf(sec), ""
	sub.ConfirmExpires, sub.ConfirmSentAt = now.Add(l.ConfirmLifetime).UTC(), now.UTC()
	if err := s.put(ctx, sub); err != nil {
		return err
	}
	cp := *sub
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if err := s.Send.Confirm(ctx, &cp, tok); err != nil {
			s.log().Warn("status page: the confirmation mail failed", "subscriber", cp.ID, "err", err)
		}
	}()
	return nil
}

// room reports whether one more subscriber fits under statuspage.subscribers.max.
// The count is read at most once a minute (one paged list).
func (s *Subscriptions) room(ctx context.Context, l Limits) bool {
	s.countMu.Lock()
	defer s.countMu.Unlock()
	if s.countAt.IsZero() || s.now().Sub(s.countAt) > time.Minute {
		n := 0
		if err := s.each(ctx, func(*Subscriber) error { n++; return nil }); err == nil {
			s.count, s.countAt = n, s.now()
		}
	}
	return s.count < l.Max
}

// Outcomes of a confirmation or unsubscribe link.
const (
	LinkOK      = "ok"
	LinkAlready = "already"
	LinkInvalid = "invalid" // unknown, used or expired
)

// Peek reads a confirmation link without using it (the GET page).
func (s *Subscriptions) Peek(ctx context.Context, tok string) (*Subscriber, string) {
	id, sec, ok := splitToken(tok)
	if !ok {
		return nil, LinkInvalid
	}
	sub, err := s.get(ctx, id)
	if err != nil {
		return nil, LinkInvalid
	}
	h := []byte(hashOf(sec))
	if sub.Confirmed && sub.UsedConfirmHash != "" && subtle.ConstantTimeCompare(h, []byte(sub.UsedConfirmHash)) == 1 {
		return sub, LinkAlready // the same link again: only its holder can tell
	}
	if sub.ConfirmHash == "" || subtle.ConstantTimeCompare(h, []byte(sub.ConfirmHash)) != 1 || s.now().After(sub.ConfirmExpires) {
		return nil, LinkInvalid
	}
	return sub, LinkOK
}

// Confirm uses a confirmation link once: the subscription starts, the link
// stops working, and the unsubscribe token is made. A second use answers
// LinkAlready; an expired or unknown one LinkInvalid.
func (s *Subscriptions) Confirm(ctx context.Context, tok string) (*Subscriber, string, error) {
	sub, st := s.Peek(ctx, tok)
	if st != LinkOK {
		return sub, st, nil
	}
	sub.Confirmed, sub.ConfirmedAt, sub.UsedConfirmHash, sub.ConfirmHash, sub.ConfirmExpires = true, s.now().UTC(), sub.ConfirmHash, "", time.Time{}
	sub.UnsubToken = sub.ID + "." + newSecret()
	if sub.Kind == "webhook" && sub.Secret == "" {
		sub.Secret = "whsec_" + newSecret()
	}
	if err := s.put(ctx, sub); err != nil {
		return nil, "", err
	}
	return sub, LinkOK, nil
}

// Unsubscribe deletes the subscription the token names. Unknown and used
// tokens answer the same: true means the visitor sees "unsubscribed".
func (s *Subscriptions) Unsubscribe(ctx context.Context, tok string) bool {
	id, _, ok := splitToken(tok)
	if !ok {
		return true
	}
	sub, err := s.get(ctx, id)
	if err != nil || sub.UnsubToken == "" || subtle.ConstantTimeCompare([]byte(sub.UnsubToken), []byte(strings.TrimSpace(tok))) != 1 {
		return true
	}
	if err := s.Records.DeleteRecord(ctx, SubscriberKind, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log().Warn("status page: unsubscribe failed", "subscriber", id, "err", err)
		return false
	}
	s.countMu.Lock()
	s.count = max(s.count-1, 0)
	s.countMu.Unlock()
	return true
}

// Delete removes a subscriber (admins).
func (s *Subscriptions) Delete(ctx context.Context, id string) error {
	err := s.Records.DeleteRecord(ctx, SubscriberKind, id)
	if err == nil {
		s.countMu.Lock()
		s.count = max(s.count-1, 0)
		s.countMu.Unlock()
	}
	return err
}

// Enable turns a disabled subscriber back on (admins), clearing its failures.
func (s *Subscriptions) Enable(ctx context.Context, id string) (*Subscriber, error) {
	sub, err := s.get(ctx, id)
	if err != nil {
		return nil, err
	}
	sub.Disabled, sub.DisabledReason, sub.Failures = false, "", 0
	return sub, s.put(ctx, sub)
}

func (s *Subscriptions) each(ctx context.Context, fn func(*Subscriber) error) error {
	p := store.Page{Limit: 500}
	for {
		l, err := s.Records.ListRecords(ctx, store.RecordFilter{Kind: SubscriberKind}, p)
		if err != nil {
			return err
		}
		for _, r := range l.Items {
			var sub Subscriber
			if json.Unmarshal(r.Data, &sub) == nil {
				if err := fn(&sub); err != nil {
					return err
				}
			}
		}
		if l.Next == "" {
			return nil
		}
		p.After = l.Next
	}
}

// List returns one page of subscribers (admins).
func (s *Subscriptions) List(ctx context.Context, after string, limit int) ([]*Subscriber, string, error) {
	l, err := s.Records.ListRecords(ctx, store.RecordFilter{Kind: SubscriberKind}, store.Page{After: after, Limit: limit})
	if err != nil {
		return nil, "", err
	}
	out := []*Subscriber{}
	for _, r := range l.Items {
		var sub Subscriber
		if json.Unmarshal(r.Data, &sub) == nil {
			out = append(out, &sub)
		}
	}
	return out, l.Next, nil
}

// Purge deletes unconfirmed subscriptions whose link expired.
func (s *Subscriptions) Purge(ctx context.Context) (int, error) {
	now := s.now()
	var gone []string
	err := s.each(ctx, func(sub *Subscriber) error {
		if !sub.Confirmed && !sub.ConfirmExpires.IsZero() && now.After(sub.ConfirmExpires) {
			gone = append(gone, sub.ID)
		}
		return nil
	})
	for _, id := range gone {
		if err := s.Records.DeleteRecord(ctx, SubscriberKind, id); err == nil {
			s.countMu.Lock()
			s.count = max(s.count-1, 0)
			s.countMu.Unlock()
		}
	}
	return len(gone), err
}

// rateLimiter counts subscribe attempts in fixed windows, per client
// address and in total, so a flood cannot mail-bomb or fill the list.
type rateLimiter struct {
	mu    sync.Mutex
	start time.Time
	total int
	per   map[string]int
}

func (r *rateLimiter) allow(client string, now time.Time, l Limits) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.per == nil || now.Sub(r.start) >= l.Window {
		r.start, r.total, r.per = now, 0, map[string]int{}
	}
	if r.total >= l.Global || r.per[client] >= l.PerAddress {
		return false
	}
	r.total++
	r.per[client]++
	return true
}

// String names a subscriber for logs and notices without the whole address.
func (sub *Subscriber) String() string {
	if sub.Kind == "webhook" {
		return fmt.Sprintf("webhook %s (%s)", hostOnly(sub.URL), MaskEmail(sub.Email))
	}
	return MaskEmail(sub.Email)
}

// MaskEmail shows the first letter and the domain: a***@example.com.
func MaskEmail(e string) string {
	local, dom, ok := strings.Cut(e, "@")
	if !ok || local == "" {
		return "***"
	}
	return local[:1] + "***@" + dom
}

func hostOnly(u string) string {
	if i := strings.Index(u, "://"); i >= 0 {
		rest := u[i+3:]
		if j := strings.IndexByte(rest, '/'); j >= 0 {
			return u[:i+3+j]
		}
	}
	return u
}
