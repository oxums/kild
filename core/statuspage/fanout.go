package statuspage

// The fan-out of incident updates to subscribers (D284).
//
// Posting an update writes one outbox record per incident (id = incident
// id), replacing any older one: an update superseded before it reached a
// subscriber is never sent to that subscriber (collapsed), only the newer
// one. A drain walks the subscribers in id order in pages of Batch, sends
// at most Rate a second, and saves its cursor after each page, so a restart
// resumes where it stopped (at most one page is sent twice). When a newer
// update replaces the outbox mid-walk, the walk starts over with it.
// Several servers may share a database: a short lease on the outbox keeps
// one sender per incident.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lu2000luk/kild/core/store"
)

// Message is one update as subscribers get it.
type Message struct {
	IncidentID string    `json:"incidentId"`
	Kind       string    `json:"kind,omitempty"` // "" incident, maintenance
	Title      string    `json:"title"`
	Status     string    `json:"status"`
	Impact     string    `json:"impact"`
	Body       string    `json:"body"`
	At         time.Time `json:"at"`
}

// Outbox is the update waiting to go out for one incident.
type Outbox struct {
	Message    Message   `json:"message"`
	Seq        int64     `json:"seq" doc:"When it was queued (ns): a newer one replaces it."`
	Cursor     string    `json:"cursor,omitempty" doc:"The last subscriber page done."`
	Sent       int       `json:"sent"`
	Owner      string    `json:"owner,omitempty"`
	LeaseUntil time.Time `json:"leaseUntil,omitzero"`
}

// PermanentError marks a failure retrying cannot fix (a hard bounce, a
// webhook that answered 410 Gone): the subscriber is disabled at once.
type PermanentError struct{ Err error }

func (e *PermanentError) Error() string { return e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

// Deliverer sends one update to one subscriber.
type Deliverer interface {
	Deliver(ctx context.Context, sub *Subscriber, m Message) error
}

// FanoutLimits are statuspage.subscribers.send_rate, batch and max_failures.
type FanoutLimits struct {
	Rate        float64 // sends per second
	Batch       int
	MaxFailures int
	Lease       time.Duration
}

// Enqueue queues an update for every confirmed subscriber.
func (s *Subscriptions) Enqueue(ctx context.Context, m Message) error {
	ob := Outbox{Message: m, Seq: s.now().UnixNano()}
	return s.putOutbox(ctx, &ob)
}

// Drop forgets an incident's queued update (the incident was deleted).
func (s *Subscriptions) Drop(ctx context.Context, incidentID string) {
	if err := s.Records.DeleteRecord(ctx, OutboxKind, incidentID); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log().Warn("status page: dropping a queued update failed", "incident", incidentID, "err", err)
	}
}

func (s *Subscriptions) putOutbox(ctx context.Context, ob *Outbox) error {
	b, err := json.Marshal(ob)
	if err != nil {
		return err
	}
	return s.Records.PutRecord(ctx, &store.Record{Kind: OutboxKind, ID: ob.Message.IncidentID, Scope: "instance", Data: b})
}

func (s *Subscriptions) getOutbox(ctx context.Context, id string) (*Outbox, error) {
	r, err := s.Records.GetRecord(ctx, OutboxKind, id)
	if err != nil {
		return nil, err
	}
	var ob Outbox
	if err := json.Unmarshal(r.Data, &ob); err != nil {
		return nil, err
	}
	return &ob, nil
}

// Drain sends every queued update. owner names this server for the lease;
// sleep waits between sends (nil: a real timer).
func (s *Subscriptions) Drain(ctx context.Context, d Deliverer, f FanoutLimits, owner string, sleep func(context.Context, time.Duration) error) error {
	if sleep == nil {
		sleep = sleepCtx
	}
	l, err := s.Records.ListRecords(ctx, store.RecordFilter{Kind: OutboxKind}, store.Page{Limit: 100})
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range l.Items {
		if err := s.drainOne(ctx, d, f, owner, r.ID, sleep); err != nil {
			errs = append(errs, fmt.Errorf("incident %s: %w", r.ID, err))
		}
	}
	return errors.Join(errs...)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// claim takes the outbox's lease, or answers nil when another server holds it.
func (s *Subscriptions) claim(ctx context.Context, id, owner string, lease time.Duration) (*Outbox, error) {
	ob, err := s.getOutbox(ctx, id)
	if err != nil {
		return nil, err
	}
	now := s.now()
	if ob.Owner != "" && ob.Owner != owner && now.Before(ob.LeaseUntil) {
		return nil, nil
	}
	ob.Owner, ob.LeaseUntil = owner, now.Add(lease)
	if err := s.putOutbox(ctx, ob); err != nil {
		return nil, err
	}
	// shortcut: read back instead of a compare-and-swap; two servers racing within one write may both send a page. Upgrade with a conditional record write.
	again, err := s.getOutbox(ctx, id)
	if err != nil || again.Owner != owner {
		return nil, err
	}
	return again, nil
}

func (s *Subscriptions) drainOne(ctx context.Context, d Deliverer, f FanoutLimits, owner, id string, sleep func(context.Context, time.Duration) error) error {
	if f.Lease <= 0 {
		f.Lease = 2 * time.Minute
	}
	ob, err := s.claim(ctx, id, owner, f.Lease)
	if err != nil || ob == nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	pace := time.Duration(0)
	if f.Rate > 0 {
		pace = time.Duration(float64(time.Second) / f.Rate)
	}
	batch := max(f.Batch, 1)
	for {
		page, err := s.Records.ListRecords(ctx, store.RecordFilter{Kind: SubscriberKind}, store.Page{After: ob.Cursor, Limit: batch})
		if err != nil {
			return err
		}
		for _, r := range page.Items {
			var sub Subscriber
			if json.Unmarshal(r.Data, &sub) != nil || !sub.Confirmed || sub.Disabled {
				continue
			}
			if err := sleep(ctx, pace); err != nil {
				return err
			}
			s.result(ctx, &sub, d.Deliver(ctx, &sub, ob.Message), f.MaxFailures)
			ob.Sent++
		}
		cur, err := s.getOutbox(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return nil // the incident was deleted
		}
		if err != nil {
			return err
		}
		if cur.Seq != ob.Seq { // a newer update: the rest get only that one, everyone gets it
			cur.Cursor, cur.Sent, cur.Owner, cur.LeaseUntil = "", 0, owner, s.now().Add(f.Lease)
			ob = cur
			if err := s.putOutbox(ctx, ob); err != nil {
				return err
			}
			continue
		}
		if page.Next == "" {
			return s.Records.DeleteRecord(ctx, OutboxKind, id)
		}
		ob.Cursor, ob.LeaseUntil = page.Next, s.now().Add(f.Lease)
		if err := s.putOutbox(ctx, ob); err != nil {
			return err
		}
	}
}

// result counts failures and disables a subscriber that keeps failing or
// failed for good. A success after failures resets the count.
func (s *Subscriptions) result(ctx context.Context, sub *Subscriber, err error, maxFailures int) {
	now := s.now().UTC()
	if err == nil {
		if sub.Failures == 0 && now.Sub(sub.LastSentAt) < time.Hour {
			return // nothing new worth a write
		}
		sub.Failures, sub.LastSentAt = 0, now
	} else {
		sub.Failures++
		var perm *PermanentError
		if errors.As(err, &perm) || (maxFailures > 0 && sub.Failures >= maxFailures) {
			sub.Disabled = true
			sub.DisabledReason = fmt.Sprintf("Disabled on %s after %d failed sends; the last: %v", now.Format("2006-01-02"), sub.Failures, err)
			if errors.As(err, &perm) {
				sub.DisabledReason = fmt.Sprintf("Disabled on %s: %v", now.Format("2006-01-02"), err)
			}
			s.log().Info("status page: subscriber disabled", "subscriber", sub.String(), "err", err)
		}
	}
	if perr := s.put(ctx, sub); perr != nil {
		s.log().Warn("status page: saving a subscriber failed", "subscriber", sub.ID, "err", perr)
	}
}
