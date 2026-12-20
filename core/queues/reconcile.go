package queues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
)

// KindRecord is the record kind of a queue resource's store state ("queue.resource", id = resource id).
const KindRecord = "queue.resource"

// Record is what the core knows about a queue's storage: which store holds
// it, the settings last applied, and when it was deleted (its messages are
// kept until the grace period ends, so undoing the delete brings them back).
type Record struct {
	ResourceID    string          `json:"resourceId"`
	EnvironmentID string          `json:"environmentId"`
	ProjectID     string          `json:"projectId"`
	Name          string          `json:"name"`
	Instance      string          `json:"instance"`
	Settings      json.RawMessage `json:"settings,omitempty"` // queue.v1 Settings as JSON, the last applied
	CreatedAt     time.Time       `json:"createdAt"`
	DeletedAt     *time.Time      `json:"deletedAt,omitempty"`
}

func putRecord(ctx context.Context, ops store.Ops, r *Record) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return ops.PutRecord(ctx, &store.Record{Kind: KindRecord, ID: r.ResourceID, Scope: "environment", ScopeID: r.EnvironmentID, Data: data})
}

func (s *Service) list(ctx context.Context, f store.RecordFilter) ([]*Record, error) {
	f.Kind = KindRecord
	l, err := s.st.ListRecords(ctx, f, store.Page{Limit: 100_000})
	if err != nil {
		return nil, err
	}
	out := make([]*Record, 0, len(l.Items))
	for _, raw := range l.Items {
		var r Record
		if json.Unmarshal(raw.Data, &r) == nil {
			out = append(out, &r)
		}
	}
	return out, nil
}

// Record returns a queue's record, from memory once reconciled.
func (s *Service) Record(ctx context.Context, resID string) (*Record, error) {
	s.mu.Lock()
	r := s.recs[resID]
	s.mu.Unlock()
	if r != nil {
		c := *r
		return &c, nil
	}
	raw, err := s.st.GetRecord(ctx, KindRecord, resID)
	if err != nil {
		return nil, err
	}
	var out Record
	if err := json.Unmarshal(raw.Data, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GraceEnd is when a deleted queue's messages are erased.
func (s *Service) GraceEnd(r *Record) time.Time {
	if r.DeletedAt == nil {
		return time.Time{}
	}
	return r.DeletedAt.Add(SetGrace.Get(s.cfg, nil))
}

func (s *Service) lockEnv(id string) func() {
	s.mu.Lock()
	m := s.envMu[id]
	if m == nil {
		m = new(sync.Mutex)
		s.envMu[id] = m
	}
	s.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// Reconcile brings an environment's queue stores in line with its head
// document: a new queue gets its storage (Ensure, idempotent), a changed
// config is applied, a removed queue starts its grace period, and one past it
// is erased. Per-queue failures are logged once and retried on the next pass.
func (s *Service) Reconcile(ctx context.Context, envID string) error {
	defer s.lockEnv(envID)()
	recs, err := s.list(ctx, store.RecordFilter{Scope: "environment", ScopeIDs: []string{envID}})
	if err != nil {
		return err
	}
	doc := domain.NewDocument()
	if rev, err := s.st.GetRevision(ctx, envID, 0); err == nil {
		doc = rev.Document
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	pid, err := s.ProjectOf(ctx, envID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			pid = "" // the environment is gone: erase what is past its grace below
		} else {
			return err
		}
	}
	byRes := map[string]*Record{}
	for _, r := range recs {
		byRes[r.ResourceID] = r
	}
	now := s.now().UTC()
	opCtx, cancel := context.WithTimeout(ctx, SetOpTimeout.Get(s.cfg, nil))
	defer cancel()
	var firstErr error
	live := map[string]bool{}
	for id, r := range doc.Resources {
		if r == nil || r.Kind != domain.KindQueue || pid == "" {
			continue
		}
		live[id] = true
		q, err := s.queueOf(pid, envID, doc, id, r)
		if err == nil {
			err = s.ensure(opCtx, q, byRes[id], now)
		}
		if err != nil {
			if s.warnOnce(id, err.Error()) {
				s.log.Warn("queue storage", "environment", envID, "queue", r.Name, "err", err)
			}
			firstErr = cmpErr(firstErr, fmt.Errorf("queue “%s”: %w", r.Name, err))
			continue
		}
		s.warnOnce(id, "")
		s.syncPush(ctx, q, doc)
	}
	for _, rec := range recs {
		if live[rec.ResourceID] {
			continue
		}
		s.stopPush(rec.ResourceID)
		if rec.DeletedAt == nil {
			rec.DeletedAt = &now
			if err := putRecord(ctx, s.st, rec); err != nil {
				return err
			}
			s.remember(rec)
			s.log.Info("queue deleted; messages kept for the grace period", "queue", rec.Name, "until", s.GraceEnd(rec))
		}
		if !now.Before(s.GraceEnd(rec)) {
			if err := s.erase(opCtx, rec); err != nil {
				s.log.Warn("erasing deleted queue", "queue", rec.Name, "err", err)
			}
		}
	}
	if pid != "" {
		s.moveLegacy(ctx, envID, doc)
	}
	return firstErr
}

// ensure creates or updates a queue's storage when its record says it must.
func (s *Service) ensure(ctx context.Context, q *Queue, rec *Record, now time.Time) error {
	want, _ := json.Marshal(q.Settings)
	if rec != nil && rec.DeletedAt == nil && rec.Instance == q.Instance && sameSettings(rec.Settings, q.Settings) && rec.Name == q.Name {
		s.remember(rec)
		return nil
	}
	if rec != nil && rec.Instance != q.Instance && rec.DeletedAt == nil {
		// shortcut: changing a queue's store starts it empty on the new one; the old store keeps its messages until erased by hand. Move them first (Peek + Publish) once stores can be switched in the UI.
		s.log.Warn("queue moved to another store; its messages stay on the old one", "queue", q.Name, "from", rec.Instance, "to", q.Instance)
	}
	if _, err := q.Backend.Ensure(ctx, connect.NewRequest(&queuev1.EnsureRequest{Queue: q.StoreName(), Settings: q.Settings})); err != nil {
		return err
	}
	if rec == nil {
		rec = &Record{ResourceID: q.ID, EnvironmentID: q.Env, ProjectID: q.Project, CreatedAt: now}
	}
	rec.Name, rec.Instance, rec.Settings, rec.DeletedAt = q.Name, q.Instance, want, nil
	if err := putRecord(ctx, s.st, rec); err != nil {
		return err
	}
	s.remember(rec)
	return nil
}

func sameSettings(raw json.RawMessage, want *queuev1.Settings) bool {
	if len(raw) == 0 {
		return false
	}
	var have queuev1.Settings
	if json.Unmarshal(raw, &have) != nil {
		return false
	}
	return proto.Equal(&have, want)
}

func (s *Service) cached(id string) (*Record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.recs[id]
	return r, ok
}

func (s *Service) remember(r *Record) {
	c := *r
	s.mu.Lock()
	s.recs[r.ResourceID] = &c
	s.mu.Unlock()
}

// erase deletes a queue's messages from its store and forgets it.
func (s *Service) erase(ctx context.Context, rec *Record) error {
	b, err := s.Backend(rec.Instance)
	if err != nil {
		return err
	}
	if _, err := b.Delete(ctx, connect.NewRequest(&queuev1.DeleteRequest{Queue: Name(rec.ProjectID, rec.ResourceID)})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		return err
	}
	if err := s.st.DeleteRecord(ctx, KindRecord, rec.ResourceID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	s.mu.Lock()
	delete(s.recs, rec.ResourceID)
	delete(s.samples, rec.ResourceID)
	delete(s.seen, rec.ResourceID)
	s.mu.Unlock()
	return nil
}

// Run reconciles after new revisions and on an interval, samples metrics and
// runs push delivery, until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTimer(0)
	defer t.Stop()
	m := time.NewTimer(SetMetricsEvery.Get(s.cfg, nil))
	defer m.Stop()
	s.mu.Lock()
	s.base = ctx
	s.mu.Unlock()
	defer s.stopAllPush()
	for {
		select {
		case <-ctx.Done():
			return
		case env := <-s.kick:
			if err := s.Reconcile(ctx, env); err != nil && ctx.Err() == nil {
				s.log.Debug("queue reconcile", "environment", env, "err", err)
			}
		case <-t.C:
			s.sweep(ctx)
			t.Reset(SetReconcile.Get(s.cfg, nil))
		case <-m.C:
			s.sample(ctx)
			m.Reset(SetMetricsEvery.Get(s.cfg, nil))
		}
	}
}

// Kick asks for an environment's reconcile (after an apply, a rotation).
func (s *Service) Kick(envID string) {
	select {
	case s.kick <- envID:
	default:
	}
}

// sweep reconciles every environment with queue records or queue resources.
func (s *Service) sweep(ctx context.Context) {
	recs, err := s.list(ctx, store.RecordFilter{})
	if err != nil {
		s.log.Warn("queue sweep", "err", err)
		return
	}
	envs := map[string]bool{}
	for _, r := range recs {
		envs[r.EnvironmentID] = true
	}
	if s.o.Envs != nil { // queues created while this server was down, or whose kick was dropped
		for _, env := range s.o.Envs(ctx) {
			if envs[env] {
				continue
			}
			doc, err := s.o.Head(ctx, env)
			if err != nil {
				continue
			}
			for id, r := range doc.Resources {
				if r != nil && r.Kind == domain.KindQueue {
					if rec, _ := s.cached(id); rec == nil {
						envs[env] = true
						break
					}
				}
			}
		}
	}
	for env := range envs {
		if ctx.Err() != nil {
			return
		}
		if err := s.Reconcile(ctx, env); err != nil {
			s.log.Debug("queue reconcile", "environment", env, "err", err)
		}
	}
}

// warnOnce records msg as a queue's current error and reports whether it is new ("" clears).
func (s *Service) warnOnce(id, msg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.warned[id] == msg {
		return false
	}
	if msg == "" {
		delete(s.warned, id)
	} else {
		s.warned[id] = msg
	}
	return true
}

// Problem is a queue's current storage error ("" when fine), for the dashboard.
func (s *Service) Problem(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.warned[id]
}

func cmpErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}
