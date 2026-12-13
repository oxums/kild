package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
)

const cursorID = "dispatch"

type cursorData struct {
	Seq uint64 `json:"seq"`
}

// dispatchLoop follows the outbox until ctx ends: woken by commits that
// carry a mapped event, and every webhooks.dispatch.poll otherwise.
func (s *Service) dispatchLoop(ctx context.Context) {
	for {
		n, err := s.DispatchOnce(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Warn("webhook dispatch failed; retrying", "err", err)
		}
		if err == nil && n >= setBatch.Get(s.cfg, config.Instance) {
			continue // more waiting
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-time.After(setPoll.Get(s.cfg, config.Instance)):
		}
	}
}

// DispatchOnce reads one batch of events after the cursor and, in one
// transaction, creates their deliveries, enqueues their first attempts and
// moves the cursor: a crash leaves either all of it or none, so no event is
// lost or fanned out twice. It returns how many events it read.
func (s *Service) DispatchOnce(ctx context.Context) (int, error) {
	cur, err := s.st.GetRecord(ctx, kindCursor, cursorID)
	if errors.Is(err, store.ErrNotFound) {
		// First start: begin at the head; history is not replayed.
		head, err := s.st.HeadSeq(ctx)
		if err != nil {
			return 0, err
		}
		return 0, s.putCursor(ctx, s.st, head)
	}
	if err != nil {
		return 0, err
	}
	var c cursorData
	if err := json.Unmarshal(cur.Data, &c); err != nil {
		return 0, err
	}
	evs, err := s.st.EventsAfter(ctx, c.Seq, nil, setBatch.Get(s.cfg, config.Instance))
	if err != nil || len(evs) == 0 {
		return 0, err
	}
	if evs[0].Seq > c.Seq+1 && c.Seq > 0 {
		if oldest, err := s.st.OldestSeq(ctx); err == nil && oldest > c.Seq+1 {
			s.log.Warn("events were pruned before webhooks saw them; those events are not delivered",
				"from", c.Seq+1, "to", oldest-1, "fix", "raise the event log retention, or keep the server running")
		}
	}
	var mappedEvs []*event
	projects := map[string]bool{}
	for _, ev := range evs {
		if !mapped(ev.Kind) {
			continue
		}
		if m := s.toEvent(ctx, ev); m != nil && m.ProjectID != "" {
			mappedEvs = append(mappedEvs, m)
			projects[m.ProjectID] = true
		}
	}
	byProject := map[string][]*Endpoint{}
	if len(projects) > 0 {
		ids := make([]string, 0, len(projects))
		for id := range projects {
			ids = append(ids, id)
		}
		eps, err := s.endpoints(ctx, s.st, ids...)
		if err != nil {
			return 0, err
		}
		for _, e := range eps {
			byProject[e.ProjectID] = append(byProject[e.ProjectID], e)
		}
	}
	last := evs[len(evs)-1].Seq
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		for _, ev := range mappedEvs {
			for _, ep := range byProject[ev.ProjectID] {
				if !ep.wants(ev) {
					continue
				}
				d, err := s.newDelivery(ep, ev)
				if err != nil {
					s.log.Warn("could not build a webhook payload", "webhook", ep.ID, "type", ev.Type, "err", err)
					continue
				}
				if err := s.schedule(ctx, tx, d, s.now()); err != nil {
					return err
				}
			}
		}
		return s.putCursor(ctx, tx, last)
	})
	return len(evs), err
}

func (s *Service) putCursor(ctx context.Context, ops store.Ops, seq uint64) error {
	data, _ := json.Marshal(cursorData{Seq: seq})
	return ops.PutRecord(ctx, &store.Record{Kind: kindCursor, ID: cursorID, Scope: "instance", Data: data})
}

// wants reports whether the endpoint subscribes to ev.
func (e *Endpoint) wants(ev *event) bool {
	if e.Paused {
		return false
	}
	if ev.EnvID != "" && len(e.Environments) > 0 && !slices.Contains(e.Environments, ev.EnvID) {
		return false
	}
	return slices.ContainsFunc(e.Events, func(p string) bool { return notify.Match(p, ev.Type) })
}

func (s *Service) newDelivery(ep *Endpoint, ev *event) (*WebhookDelivery, error) {
	format := EffectiveFormat(ep.Format, ep.URL)
	body, err := render(s.cfg, format, ev)
	if err != nil {
		return nil, err
	}
	return &WebhookDelivery{ID: domain.NewID("msg"), WebhookID: ep.ID, ProjectID: ep.ProjectID, EnvironmentID: ev.EnvID, EventType: ev.Type,
		EventSeq: ev.Seq, Test: ev.Type == TypeTest, Status: StatusPending, Format: format, Body: body, Attempts: []WebhookAttempt{}}, nil
}

type jobArgs struct {
	Delivery string `json:"delivery"`
	Token    string `json:"token"`
}

// schedule saves d with its next automatic attempt at at, and enqueues it.
func (s *Service) schedule(ctx context.Context, tx store.Tx, d *WebhookDelivery, at time.Time) error {
	d.Token = strings.TrimPrefix(domain.NewID("t"), "t_")
	d.NextAttemptAt = &at
	if err := s.putDelivery(ctx, tx, d); err != nil {
		return err
	}
	// MaxAttempts 3: HTTP outcomes are retried on our own schedule (the handler
	// returns nil for them); the job only retries store errors and crashes.
	_, err := jobs.Enqueue(ctx, tx, s.cfg, jobDeliver, jobArgs{Delivery: d.ID, Token: d.Token}, jobs.At(at), jobs.MaxAttempts(3))
	return err
}
