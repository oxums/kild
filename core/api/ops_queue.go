package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/queue"
	"github.com/lu2000luk/kild/core/store"
)

// Queues (P3, core/queue): an environment's message queues, on the system
// database. Anything with a token that may deploy sends to them; functions
// consume them (a queue trigger) with at-least-once delivery, retries with
// backoff and a dead-letter state for messages out of attempts.

// QueueView is one queue: its counts and the functions consuming it.
type QueueView struct {
	Name string `json:"name"`
	store.QueueStats
	Consumers []QueueConsumerView `json:"consumers"`
}

// QueueConsumerView is a function consuming a queue.
type QueueConsumerView struct {
	FunctionID string `json:"functionId"`
	Name       string `json:"name"`
	BatchSize  int    `json:"batchSize,omitempty"`
}

// QueueMessageView is one message.
type QueueMessageView struct {
	ID          string          `json:"id"`
	State       string          `json:"state" enum:"ready,inflight,dead"`
	Body        json.RawMessage `json:"body" doc:"The JSON it was sent with."`
	Attempts    int             `json:"attempts"`
	MaxAttempts int             `json:"maxAttempts"`
	LastError   string          `json:"lastError,omitempty" doc:"Why its last delivery failed."`
	VisibleAt   time.Time       `json:"visibleAt"`
	CreatedAt   time.Time       `json:"createdAt"`
}

// QueueSendInput sends messages.
type QueueSendInput struct {
	Messages     []any `json:"messages" minItems:"1" doc:"Message bodies: any JSON value each."`
	DelaySeconds int   `json:"delaySeconds,omitempty" minimum:"0" maximum:"43200" doc:"Deliver them no sooner than this."`
	MaxAttempts  int   `json:"maxAttempts,omitempty" minimum:"0" maximum:"1000" doc:"Deliveries before a message is dead-lettered; 0: queue.default.max_attempts."`
}

func messageView(m *store.QueueMessage) QueueMessageView {
	body := json.RawMessage(m.Body)
	if !json.Valid(body) {
		body, _ = json.Marshal(m.Body)
	}
	return QueueMessageView{ID: m.ID, State: m.State, Body: body, Attempts: m.Attempts, MaxAttempts: m.MaxAttempts, LastError: m.LastError, VisibleAt: m.VisibleAt, CreatedAt: m.CreatedAt}
}

func (s *Server) registerQueues() {
	tags := []string{"Queues"}

	type envIn struct {
		EnvID string `path:"envId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-queues", Method: http.MethodGet, Path: "/v1/environments/{envId}/queues", Tags: tags,
		Summary: "An environment's queues", Description: "Every queue that holds messages or that a function consumes, with its counts by state (one query) and its consumers."},
		func(ctx context.Context, in *envIn) (*struct{ Body []QueueView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.EnvID)
			if err != nil {
				return nil, s.fail(err)
			}
			stats, err := s.st.QueueStats(ctx, e.ID+"/", time.Now())
			if err != nil {
				return nil, s.fail(err)
			}
			head, err := s.st.GetRevision(ctx, e.ID, 0)
			if err != nil {
				return nil, s.fail(err)
			}
			byName := map[string]*QueueView{}
			for _, st := range stats {
				_, name := queue.Name(st.Queue)
				byName[name] = &QueueView{Name: name, QueueStats: st, Consumers: []QueueConsumerView{}}
			}
			for id, r := range head.Document.Resources {
				if r.Kind != domain.KindFunction {
					continue
				}
				for _, c := range functions.Of(r).Queues {
					v := byName[c.Queue]
					if v == nil {
						v = &QueueView{Name: c.Queue, QueueStats: store.QueueStats{Queue: queue.Scoped(e.ID, c.Queue)}, Consumers: []QueueConsumerView{}}
						byName[c.Queue] = v
					}
					v.Consumers = append(v.Consumers, QueueConsumerView{FunctionID: id, Name: r.Name, BatchSize: c.BatchSize})
				}
			}
			out := make([]QueueView, 0, len(byName))
			for _, v := range byName {
				sort.Slice(v.Consumers, func(i, j int) bool { return v.Consumers[i].Name < v.Consumers[j].Name })
				out = append(out, *v)
			}
			sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
			return &struct{ Body []QueueView }{out}, nil
		})

	type sendIn struct {
		EnvID string `path:"envId"`
		Name  string `path:"name"`
		Body  QueueSendInput
	}
	type sent struct {
		IDs []string `json:"ids"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "send-queue-messages", Method: http.MethodPost, Path: "/v1/environments/{envId}/queues/{name}/messages", Tags: tags,
		Summary: "Send messages to a queue", DefaultStatus: http.StatusAccepted,
		Description: "Stores them durably (one transaction) and wakes the queue's consumers. A queue exists once it has a message or a consumer: no setup needed."},
		func(ctx context.Context, in *sendIn) (*struct{ Body sent }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Deploy, in.EnvID)
			if err != nil {
				return nil, s.fail(err)
			}
			bodies := make([]string, len(in.Body.Messages))
			for i, m := range in.Body.Messages {
				bodies[i] = string(mustJSON(m))
			}
			attempts := in.Body.MaxAttempts
			if attempts == 0 {
				attempts = queue.SetMaxAttempts.Get(s.cfg, s.envChain(ctx, e))
			}
			ids, err := s.queue.Send(ctx, queue.Scoped(e.ID, in.Name), bodies, attempts, time.Duration(in.Body.DelaySeconds)*time.Second)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body sent }{sent{IDs: ids}}, nil
		})

	type listIn struct {
		EnvID string `path:"envId"`
		Name  string `path:"name"`
		State string `query:"state" enum:"ready,inflight,dead," doc:"Default: every state."`
		PageQuery
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-queue-messages", Method: http.MethodGet, Path: "/v1/environments/{envId}/queues/{name}/messages", Tags: tags,
		Summary: "A queue's messages, oldest first", Description: "state=dead lists the dead-letter queue: messages out of attempts, with their last error."},
		func(ctx context.Context, in *listIn) (*struct{ Body store.List[QueueMessageView] }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.EnvID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := queue.ValidName(in.Name); err != nil {
				return nil, s.fail(err)
			}
			l, err := s.st.ListQueueMessages(ctx, queue.Scoped(e.ID, in.Name), in.State, store.Page{After: in.After, Limit: in.Limit})
			if err != nil {
				return nil, s.fail(err)
			}
			out := store.List[QueueMessageView]{Next: l.Next, Items: make([]QueueMessageView, len(l.Items))}
			for i, m := range l.Items {
				out.Items[i] = messageView(m)
			}
			return &struct{ Body store.List[QueueMessageView] }{out}, nil
		})

	type redriveIn struct {
		EnvID string `path:"envId"`
		Name  string `path:"name"`
		Body  struct {
			IDs []string `json:"ids,omitempty" doc:"Dead messages to deliver again; empty: all of them."`
		}
	}
	type count struct {
		Count int `json:"count"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "redrive-queue", Method: http.MethodPost, Path: "/v1/environments/{envId}/queues/{name}/redrive", Tags: tags,
		Summary: "Deliver dead-lettered messages again", Description: "Moves them back to ready with their attempts reset. Fix what made them fail first: they are delivered to the same consumers."},
		func(ctx context.Context, in *redriveIn) (*struct{ Body count }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Deploy, in.EnvID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := queue.ValidName(in.Name); err != nil {
				return nil, s.fail(err)
			}
			var n int
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				var err error
				if n, err = tx.RedriveQueueMessages(ctx, queue.Scoped(e.ID, in.Name), in.Body.IDs); err != nil {
					return err
				}
				return audit.Record(ctx, tx, audit.Entry{Action: "queue.redriven", TargetKind: "queue", TargetID: queue.Scoped(e.ID, in.Name), TargetName: in.Name,
					WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]any{"count": n, "ids": in.Body.IDs}})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body count }{count{n}}, nil
		})

	type purgeIn struct {
		EnvID   string `path:"envId"`
		Name    string `path:"name"`
		State   string `query:"state" enum:"ready,dead" required:"true" doc:"Which messages to delete."`
		Confirm string `query:"confirm" doc:"Must be the queue's name: purging cannot be undone."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "purge-queue", Method: http.MethodDelete, Path: "/v1/environments/{envId}/queues/{name}/messages", Tags: tags,
		Summary: "Delete a queue's ready or dead messages", Description: "Cannot be undone, so confirm must repeat the queue's name. Messages being delivered (inflight) are never purged. Audited."},
		func(ctx context.Context, in *purgeIn) (*struct{ Body count }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Deploy, in.EnvID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := queue.ValidName(in.Name); err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != in.Name {
				return nil, problem(http.StatusBadRequest, "confirm_required", "Confirm the purge",
					fmt.Sprintf("Purging deletes the %s messages of %s for good. Repeat the queue's name: ?confirm=%s.", in.State, in.Name, in.Name))
			}
			var n int
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				var err error
				if n, err = tx.PurgeQueueMessages(ctx, queue.Scoped(e.ID, in.Name), in.State); err != nil {
					return err
				}
				return audit.Record(ctx, tx, audit.Entry{Action: "queue.purged", TargetKind: "queue", TargetID: queue.Scoped(e.ID, in.Name), TargetName: in.Name,
					WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]any{"count": n, "state": in.State}})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body count }{count{n}}, nil
		})
}
