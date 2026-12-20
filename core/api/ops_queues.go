package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/queues"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
)

// Queue resources (P3b, D207, D251 to D254): the queue kind on the canvas,
// the data API at /v1/data/ through which services reach it with a resource
// token, push delivery, and the dashboard routes under /v1/queues/{id}.
// The older environment queues (ops_queue.go) keep working; a function
// trigger or a send naming a queue resource goes to the resource (core/queues Router).

type queuesState struct {
	svc  *queues.Service
	data *dataapi.Server
	root dataapi.Key // the instance root signing key, loaded at Start; zero until then
}

var queueSchema = mustJSON(map[string]any{
	"type": "object",
	"x-ui": x{"groups": x{
		"Delivery": x{"icon": "send", "description": "How long a consumer has to finish a message and how failures are retried.", "docs": docs + "#queues", "order": 1},
		"Messages": x{"icon": "inbox", "description": "Limits and defaults of published messages.", "docs": docs + "#queues", "order": 2},
		"Push":     x{"icon": "arrow-right-left", "description": "Kild posts each message to these services or functions; a 2xx answer acknowledges it.", "docs": docs + "#queues", "order": 3},
	}},
	"properties": map[string]any{
		"visibility": x{"x-kild-impact": "none", "type": "integer", "title": "Visibility timeout", "default": 0, "minimum": 0, "maximum": 12 * 3_600_000,
			"description": "How long a pulled message stays hidden. Not acknowledged by then, it is delivered again. 0: queue.default.visibility_timeout.", "x-ui": x{"widget": "duration", "group": "Delivery"}},
		"maxAttempts": x{"x-kild-impact": "none", "type": "integer", "title": "Delivery attempts", "default": 0, "minimum": 0, "maximum": 1000,
			"description": "Deliveries before a message moves to the dead letters. 0: queue.default.max_attempts.", "x-ui": x{"group": "Delivery"}},
		"retry": x{"x-kild-impact": "none", "type": "object", "title": "Retry backoff", "x-ui": x{"group": "Delivery"},
			"description": "After a failed delivery: wait base, doubling each attempt, at most max. 0: queue.retry.base and queue.retry.max.",
			"properties": x{
				"base": x{"type": "integer", "title": "Base", "default": 0, "minimum": 0, "maximum": 3_600_000, "x-ui": x{"widget": "duration"}},
				"max":  x{"type": "integer", "title": "Max", "default": 0, "minimum": 0, "maximum": 24 * 3_600_000, "x-ui": x{"widget": "duration"}},
			}},
		"delay": x{"x-kild-impact": "none", "type": "integer", "title": "Delivery delay", "default": 0, "minimum": 0, "maximum": 24 * 3_600_000,
			"description": "Every message waits this long before its first delivery, unless it sets its own.", "x-ui": x{"widget": "duration", "group": "Messages"}},
		"dedupWindow": x{"x-kild-impact": "none", "type": "integer", "title": "Deduplication window", "default": 0, "minimum": 0, "maximum": 7 * 24 * 3_600_000,
			"description": "A message whose deduplication id was seen within this is not stored again. 0: queue.dedup.window.", "x-ui": x{"widget": "duration", "group": "Messages"}},
		"maxBytes": x{"x-kild-impact": "none", "type": "integer", "title": "Largest message", "default": 0, "minimum": 0, "maximum": 16 << 20,
			"description": "Bigger messages are refused (400). 0: queue.message.max_bytes.", "x-ui": x{"widget": "bytes", "group": "Messages"}},
		"push": x{"x-kild-impact": "none", "type": "array", "title": "Push targets", "maxItems": 16, "x-ui": x{"group": "Push"},
			"description": "Services or functions Kild delivers messages to. A sleeping service is woken first; a deleted one pauses delivery and says so here.",
			"items": x{"type": "object", "required": []string{"target"}, "properties": x{
				"target":      x{"type": "string", "title": "Target", "description": "A service or function of this environment (its id)."},
				"path":        x{"type": "string", "title": "Path", "default": "/", "maxLength": 1024},
				"port":        x{"type": "integer", "title": "Port", "default": 0, "minimum": 0, "maximum": 65535, "description": "0: the service's HTTP port."},
				"concurrency": x{"type": "integer", "title": "Concurrency", "default": 1, "minimum": 1, "maximum": 1000},
				"rate":        x{"type": "number", "title": "Rate", "default": 0, "minimum": 0, "maximum": 100_000, "description": "Most messages a second; 0: no limit."},
			}}},
		"tokenGeneration": x{"x-kild-impact": "none", "type": "integer", "title": "Token generation", "default": 0, "minimum": 0,
			"description": "Bumped by Rotate tokens: tokens of an older generation are refused.", "x-ui": x{"hidden": true}},
	},
})

// registerQueueResources wires queue resources (after registerAnalytics: built-in queues live in its project data files).
func (s *Server) registerQueueResources() {
	q := &queuesState{}
	s.qr = q
	var db = s.an.db
	conn := func(id string) (component.Conn, error) {
		if s.host == nil {
			return component.Conn{}, errors.New("no component host")
		}
		return s.host.Conn(id)
	}
	q.svc = queues.New(queues.Options{Store: s.st, Config: s.cfg, Log: s.log.With("area", "queues"), DB: db, Conn: conn,
		Head: func(ctx context.Context, envID string) (*domain.Document, error) {
			doc, _, err := s.index.state(ctx, envID)
			return doc, err
		},
		EnvOf: s.index.env,
		Envs:  s.index.envIDs,
		Live: func(ctx context.Context, envID, kind, id string, data any) {
			s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicEnv(envID), kind, id, data))
		},
		Target: s.queueTarget,
	})
	q.data = dataapi.New(dataapi.Options{Config: s.cfg, Log: s.log.With("area", "dataapi"),
		Lookup: s.dataResource,
		Keys: func(_ context.Context, env string) ([]dataapi.Key, error) {
			if len(q.root.Secret) == 0 {
				return nil, errors.New("the data API keys are not loaded yet")
			}
			return []dataapi.Key{dataapi.EnvKey(q.root, env)}, nil
		}})
	q.svc.Register(q.data)
	vars.SetKindValues(domain.KindQueue, s.queueVars)
	if s.jobs != nil { // nil when only the OpenAPI document is built
		s.jobs.Handle(queues.JobMove, q.svc.MoveJob)
	}
	s.registerQueueResourceAPI()
}

// startQueueResources loads the signing key and runs reconcile, metrics and push.
func (s *Server) startQueueResources(ctx context.Context) {
	if s.qr == nil {
		return
	}
	root, err := dataapi.LoadRoot(ctx, s.st)
	if err != nil {
		s.log.Error("data API signing key: queue tokens are refused until it loads; check the instance's data key (kild doctor)", "err", err)
	} else {
		s.qr.root = root
	}
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.qr.svc.Run(ctx) }()
}

// dataHandler is the data API when path is under it.
func (s *Server) dataHandler(path string) http.Handler {
	if s.qr == nil || !strings.HasPrefix(path, dataapi.Prefix) {
		return nil
	}
	return s.qr.data
}

// dataResource is a data API token's resource, from the in-memory index.
func (s *Server) dataResource(ctx context.Context, id string) (dataapi.Resource, error) {
	envID, err := s.index.env(ctx, id)
	if err != nil {
		return dataapi.Resource{}, dataapi.ErrUnknown
	}
	doc, _, err := s.index.state(ctx, envID)
	if err != nil {
		return dataapi.Resource{}, err
	}
	r := doc.Resources[id]
	if r == nil {
		return dataapi.Resource{}, dataapi.ErrUnknown
	}
	pid, err := s.qr.svc.ProjectOf(ctx, envID)
	if err != nil {
		return dataapi.Resource{}, err
	}
	return dataapi.Resource{ID: id, Env: envID, Project: pid, Kind: r.Kind, Name: r.Name, Generation: queues.ConfigOf(r).TokenGeneration, Spec: r.Spec}, nil
}

// queueURL is a queue's data API address.
func (s *Server) queueURL(projectID, id string) string {
	base := strings.TrimRight(strings.TrimSpace(dataapi.SetPublicURL.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}})), "/")
	if base == "" {
		base = s.publicURL()
	}
	return base + dataapi.Prefix + "queues/" + id
}

// queueVars are a queue resource's platform values: QUEUE_URL and its tokens.
func (s *Server) queueVars(p vars.Platform) map[string]string {
	if s.qr == nil || p.Env == nil || p.Project == nil || len(s.qr.root.Secret) == 0 {
		return nil
	}
	k := dataapi.EnvKey(s.qr.root, p.Env.ID)
	gen := queues.ConfigOf(p.Resource).TokenGeneration
	return map[string]string{
		"QUEUE_URL":           s.queueURL(p.Project.ID, p.ResourceID),
		"QUEUE_TOKEN":         dataapi.Mint(k, p.ResourceID, gen, []string{dataapi.VerbPublish, dataapi.VerbConsume}),
		"QUEUE_PUBLISH_TOKEN": dataapi.Mint(k, p.ResourceID, gen, []string{dataapi.VerbPublish}),
	}
}

// queueTarget opens a push target: a function is invoked, a service woken
// and posted to on its private address.
func (s *Server) queueTarget(ctx context.Context, envID, resID string, p queues.Push) (queues.Sender, error) {
	doc, _, err := s.index.state(ctx, envID)
	if err != nil {
		return nil, err
	}
	r := doc.Resources[resID]
	if r == nil {
		return nil, queues.ErrTargetGone
	}
	path := p.Path
	if path == "" || path[0] != '/' {
		path = "/" + path
	}
	headers := func(d queues.Delivery) http.Header {
		h := http.Header{}
		m := d.Message
		h.Set("Content-Type", m.ContentType)
		h.Set("Kild-Queue", d.Queue.Name)
		h.Set("Kild-Message-Id", m.Id)
		h.Set("Kild-Attempt", strconv.Itoa(int(m.Attempts)))
		if m.Group != "" {
			h.Set("Kild-Group", m.Group)
		}
		h.Set("ce-specversion", "1.0")
		h.Set("ce-type", "dev.kild.queue.message")
		h.Set("ce-source", "/queues/"+d.Queue.ID)
		h.Set("ce-id", m.Id)
		h.Set("ce-time", time.UnixMilli(m.CreatedAtMs).UTC().Format(time.RFC3339Nano))
		return h
	}
	switch r.Kind {
	case domain.KindFunction:
		if s.fn == nil {
			return nil, errors.New("functions are not available on this server")
		}
		return func(ctx context.Context, d queues.Delivery) (int, error) {
			res, err := s.fn.Invoke(ctx, envID, resID, functions.Request{Trigger: functions.TriggerQueue, Method: http.MethodPost, Path: path, Header: headers(d), Body: d.Message.Body,
				Timeout: time.Duration(d.Queue.Settings.VisibilityMs) * time.Millisecond, Detail: d.Queue.Name + ": message " + d.Message.Id})
			if err != nil {
				return 0, err
			}
			if res.Error != "" && (res.Status < 200 || res.Status > 299) {
				return res.Status, errors.New(res.Error)
			}
			return res.Status, nil
		}, nil
	case domain.KindService:
		port := p.Port
		if port == 0 {
			port = vars.HTTPPort(r, deploy.DefaultPort(s.cfg, "", envID))
		}
		addr, err := s.deploy.Address(ctx, envID, resID, port)
		if errors.Is(err, deploy.ErrNotServing) {
			return nil, fmt.Errorf("%s is not running: deploy it, or resume it if it was paused", r.Name)
		}
		if err != nil {
			return nil, fmt.Errorf("%s cannot be reached: %w", r.Name, err)
		}
		return func(ctx context.Context, d queues.Delivery) (int, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+path, bytes.NewReader(d.Message.Body))
			if err != nil {
				return 0, err
			}
			req.Header = headers(d)
			resp, err := queuePushClient.Do(req)
			if err != nil {
				return 0, fmt.Errorf("posting to %s: %w", r.Name, err)
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			return resp.StatusCode, nil
		}, nil
	}
	return nil, queues.ErrTargetGone
}

// queuePushClient posts push deliveries; each delivery has its own deadline (the visibility timeout).
var queuePushClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// ---- dashboard ----

// QueueSettingsView is a queue's effective settings: its config over the defaults.
type QueueSettingsView struct {
	VisibilityMs  uint32 `json:"visibilityMs"`
	MaxAttempts   uint32 `json:"maxAttempts"`
	RetryBaseMs   uint32 `json:"retryBaseMs"`
	RetryMaxMs    uint32 `json:"retryMaxMs"`
	DelayMs       uint32 `json:"delayMs"`
	DedupWindowMs uint32 `json:"dedupWindowMs"`
	MaxBytes      uint64 `json:"maxBytes"`
}

// QueueResourceView is one queue resource for its panel and card.
type QueueResourceView struct {
	ID              string              `json:"id"`
	Name            string              `json:"name"`
	EnvironmentID   string              `json:"environmentId"`
	Store           string              `json:"store" doc:"builtin, or the q/* component instance that keeps its messages."`
	URL             string              `json:"url" doc:"The data API address services use (QUEUE_URL)."`
	Ordering        bool                `json:"ordering" doc:"The store supports ordering keys (q/builtin)."`
	Settings        QueueSettingsView   `json:"settings"`
	Stats           queues.Sample       `json:"stats"`
	Total           uint64              `json:"total" doc:"Messages it holds in every state: what deleting it would remove after the grace period."`
	Problem         string              `json:"problem,omitempty" doc:"Why its storage is not ready, and what to do."`
	Push            []queues.PushState  `json:"push"`
	Consumers       []queues.Consumer   `json:"consumers"`
	Functions       []QueueConsumerView `json:"functions" doc:"Functions with a queue trigger on it."`
	TokenGeneration int64               `json:"tokenGeneration"`
	GraceMs         int64               `json:"graceMs" doc:"How long its messages are kept after it is deleted (queue.delete_grace)."`
}

// QueueResourceMessageView is one message, for Peek.
type QueueResourceMessageView struct {
	ID          string          `json:"id"`
	Seq         uint64          `json:"seq"`
	State       string          `json:"state" enum:"ready,inflight,dead"`
	ContentType string          `json:"contentType"`
	Body        json.RawMessage `json:"body,omitempty" doc:"The body, when it is JSON."`
	Data        string          `json:"data,omitempty" doc:"The body as base64, when it is not JSON."`
	Size        int             `json:"size"`
	Group       string          `json:"group,omitempty"`
	DedupID     string          `json:"dedupId,omitempty"`
	Attempts    uint32          `json:"attempts"`
	MaxAttempts uint32          `json:"maxAttempts"`
	LastError   string          `json:"lastError,omitempty"`
	VisibleAt   time.Time       `json:"visibleAt"`
	CreatedAt   time.Time       `json:"createdAt"`
}

var queueStates = map[string]queuev1.State{"ready": queuev1.State_STATE_READY, "inflight": queuev1.State_STATE_INFLIGHT, "dead": queuev1.State_STATE_DEAD}

func queueMessageView(m *queuev1.Message) QueueResourceMessageView {
	w := queues.Wire(m)
	st := "ready"
	for k, v := range queueStates {
		if v == m.State {
			st = k
		}
	}
	return QueueResourceMessageView{ID: m.Id, Seq: m.Seq, State: st, ContentType: m.ContentType, Body: w.Body, Data: w.Data, Size: len(m.Body), Group: m.Group, DedupID: m.DedupId,
		Attempts: m.Attempts, MaxAttempts: m.MaxAttempts, LastError: m.LastError, VisibleAt: time.UnixMilli(m.VisibleAtMs).UTC(), CreatedAt: time.UnixMilli(m.CreatedAtMs).UTC()}
}

// queueOn refuses when queues are off.
func (s *Server) queueOn(projectID string) error {
	if s.qr == nil {
		return problem(http.StatusServiceUnavailable, "unavailable", "Queues are not available", "This server runs without queue support.")
	}
	if !queues.Flag.OnFor(s.cfg, projectID) {
		return problem(http.StatusNotFound, "feature_off", "Queues are turned off",
			"An admin turned flags.queues off. Turn it on: kild config set flags.queues true.")
	}
	return nil
}

// queueRes resolves a queue resource for a dashboard operation.
func (s *Server) queueRes(ctx context.Context, act authz.Action, id string) (*domain.Environment, *domain.Project, *domain.Revision, *queues.Queue, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, nil, nil, s.fail(err)
	}
	e, pr, head, r, err := s.resource(ctx, p, act, id)
	if err != nil {
		return nil, nil, nil, nil, s.fail(err)
	}
	if r.Kind != domain.KindQueue {
		return nil, nil, nil, nil, problem(http.StatusNotFound, "not_a_queue", "Not a queue", fmt.Sprintf("%s is a %s. Queue operations take a queue resource's id.", r.Name, r.Kind))
	}
	if err := s.queueOn(pr.ID); err != nil {
		return nil, nil, nil, nil, err
	}
	q, err := s.qr.svc.Get(ctx, id)
	if err != nil {
		return nil, nil, nil, nil, s.queueFail(err)
	}
	return e, pr, head, q, nil
}

// queueFail maps a store error to a problem that says what, why and the fix.
func (s *Server) queueFail(err error) error {
	switch {
	case errors.Is(err, queues.ErrNoStore):
		return problem(http.StatusServiceUnavailable, "store_unavailable", "Queue store unavailable", err.Error())
	case errors.Is(err, queues.ErrNotQueue):
		return problem(http.StatusNotFound, "not_found", "No such queue", err.Error())
	}
	msg := queues.Message(err)
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument:
		return problem(http.StatusBadRequest, "invalid", "Invalid request", msg)
	case connect.CodeNotFound:
		return problem(http.StatusServiceUnavailable, "not_ready", "The queue is not ready yet", "Kild is still creating this queue's storage ("+msg+"). Retry in a moment; if it stays, the queue's card says why.")
	case connect.CodeFailedPrecondition:
		return problem(http.StatusConflict, "conflict", "Not possible now", msg)
	case connect.CodeResourceExhausted:
		return problem(http.StatusInsufficientStorage, "queue_full", "The queue is full", msg)
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded:
		return problem(http.StatusServiceUnavailable, "store_unavailable", "Queue store unavailable", msg)
	}
	return s.fail(err)
}

// ensureThen runs a store call, making the queue's storage first when its reconcile has not run yet.
func ensureThen[T any](ctx context.Context, s *Server, q *queues.Queue, f func() (*connect.Response[T], error)) (*connect.Response[T], error) {
	res, err := f()
	if connect.CodeOf(err) == connect.CodeNotFound {
		if rerr := s.qr.svc.Reconcile(ctx, q.Env); rerr == nil {
			res, err = f()
		}
	}
	return res, err
}

func (s *Server) queueAudit(ctx context.Context, pr *domain.Project, q *queues.Queue, action string, meta map[string]any) error {
	return s.st.Tx(ctx, func(tx store.Tx) error {
		return audit.Record(ctx, tx, audit.Entry{Action: action, TargetKind: "queue", TargetID: q.ID, TargetName: q.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: meta})
	})
}

func (s *Server) registerQueueResourceAPI() {
	tags := []string{"Queues"}
	type queueIDIn struct {
		ID string `path:"id" doc:"The queue resource's id."`
	}

	huma.Register(s.api, huma.Operation{OperationID: "get-queue-resource", Method: http.MethodGet, Path: "/v1/queues/{id}", Tags: tags,
		Summary: "A queue resource: depth, settings, consumers and push targets",
		Description: "Depth and the oldest message's age are read now; rates come from the last samples (queue.metrics.interval). Total is what deleting it would remove after the grace period."},
		func(ctx context.Context, in *queueIDIn) (*struct{ Body QueueResourceView }, error) {
			e, pr, head, q, err := s.queueRes(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, err
			}
			st := q.Settings
			v := QueueResourceView{ID: q.ID, Name: q.Name, EnvironmentID: e.ID, Store: q.Instance, URL: s.queueURL(pr.ID, q.ID),
				Settings: QueueSettingsView{VisibilityMs: st.VisibilityMs, MaxAttempts: st.MaxAttempts, RetryBaseMs: st.RetryBaseMs, RetryMaxMs: st.RetryMaxMs, DelayMs: st.DelayMs, DedupWindowMs: st.DedupWindowMs, MaxBytes: st.MaxBodyBytes},
				Problem: s.qr.svc.Problem(q.ID), Push: s.qr.svc.PushStates(q.ID), Consumers: s.qr.svc.Consumers(q.ID), Functions: []QueueConsumerView{},
				TokenGeneration: q.Config.TokenGeneration, GraceMs: queues.SetGrace.Get(s.cfg, config.Instance).Milliseconds()}
			if v.Store == "" {
				v.Store = "builtin"
			}
			if caps, err := q.Backend.GetCapabilities(ctx, connect.NewRequest(&queuev1.GetCapabilitiesRequest{})); err == nil {
				v.Ordering = caps.Msg.Capabilities.GetOrderingKey()
			}
			if res, err := ensureThen(ctx, s, q, func() (*connect.Response[queuev1.StatsResponse], error) {
				return q.Backend.Stats(ctx, connect.NewRequest(&queuev1.StatsRequest{Queue: q.StoreName()}))
			}); err == nil {
				var prev *queues.Sample
				if l := s.qr.svc.Samples(q.ID); len(l) > 0 {
					prev = &l[len(l)-1]
				}
				v.Stats = queues.SampleOf(time.Now(), res.Msg, nil)
				if prev != nil {
					v.Stats.Published, v.Stats.Acked, v.Stats.Failed = prev.Published, prev.Acked, prev.Failed
				}
				v.Total = res.Msg.Ready + res.Msg.Inflight + res.Msg.Dead
			} else if v.Problem == "" {
				v.Problem = queues.Message(err)
			}
			for id, r := range head.Document.Resources {
				if r == nil || r.Kind != domain.KindFunction {
					continue
				}
				for _, c := range functions.Of(r).Queues {
					if c.Queue == q.ID || c.Queue == q.Name {
						v.Functions = append(v.Functions, QueueConsumerView{FunctionID: id, Name: r.Name, BatchSize: c.BatchSize})
					}
				}
			}
			return &struct{ Body QueueResourceView }{v}, nil
		})

	type queueListIn struct {
		ID    string `path:"id"`
		State string `query:"state" enum:"ready,inflight,dead," doc:"Only messages in this state; empty: all."`
		After uint64 `query:"after" doc:"The next cursor of the previous page."`
		Limit int    `query:"limit" minimum:"0" maximum:"1000" doc:"0: 50."`
		Msg   string `query:"message" doc:"One message by id."`
	}
	type QueuePeekPage struct {
		Items []QueueResourceMessageView `json:"items"`
		Next  uint64                     `json:"next,omitempty" doc:"Pass as after for the next page; absent on the last."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-queue-resource-messages", Method: http.MethodGet, Path: "/v1/queues/{id}/messages", Tags: tags,
		Summary: "Peek at a queue's messages", Description: "Oldest first, without leasing them: peeking never changes delivery. Receipts are never shown."},
		func(ctx context.Context, in *queueListIn) (*struct{ Body QueuePeekPage }, error) {
			_, _, _, q, err := s.queueRes(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, err
			}
			res, err := ensureThen(ctx, s, q, func() (*connect.Response[queuev1.PeekResponse], error) {
				return q.Backend.Peek(ctx, connect.NewRequest(&queuev1.PeekRequest{Queue: q.StoreName(), State: queueStates[in.State], AfterSeq: in.After, Limit: uint32(max(in.Limit, 0)), Id: in.Msg})) //nolint:gosec // bounded
			})
			if err != nil {
				return nil, s.queueFail(err)
			}
			out := QueuePeekPage{Items: make([]QueueResourceMessageView, len(res.Msg.Messages)), Next: res.Msg.NextSeq}
			for i, m := range res.Msg.Messages {
				out.Items[i] = queueMessageView(m)
			}
			return &struct{ Body QueuePeekPage }{out}, nil
		})

	type queueSendIn struct {
		ID   string `path:"id"`
		Body struct {
			Body        string `json:"body" doc:"The message, as text (JSON is sent as application/json)."`
			ContentType string `json:"contentType,omitempty" doc:"Empty: application/json when body is JSON, else text/plain."`
			Group       string `json:"group,omitempty"`
			DedupID     string `json:"dedupId,omitempty"`
			DelayMs     int64  `json:"delayMs,omitempty" minimum:"0" maximum:"86400000"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "send-queue-resource-message", Method: http.MethodPost, Path: "/v1/queues/{id}/messages", Tags: tags,
		Summary: "Send a test message", Description: "Publishes one message as a service would, through the queue's store. Needs deploy permission."},
		func(ctx context.Context, in *queueSendIn) (*struct{ Body map[string]any }, error) {
			_, _, _, q, err := s.queueRes(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, err
			}
			ct := in.Body.ContentType
			if ct == "" {
				ct = "text/plain; charset=utf-8"
				if json.Valid([]byte(in.Body.Body)) {
					ct = "application/json"
				}
			}
			delay := in.Body.DelayMs
			if delay == 0 {
				delay = -1
			}
			res, err := ensureThen(ctx, s, q, func() (*connect.Response[queuev1.PublishResponse], error) {
				return q.Backend.Publish(ctx, connect.NewRequest(&queuev1.PublishRequest{Queue: q.StoreName(), Messages: []*queuev1.OutMessage{{Body: []byte(in.Body.Body), ContentType: ct, Group: in.Body.Group, DedupId: in.Body.DedupID, DelayMs: delay}}}))
			})
			if err != nil {
				return nil, s.queueFail(err)
			}
			return &struct{ Body map[string]any }{map[string]any{"id": res.Msg.Ids[0], "duplicate": len(res.Msg.Duplicate) > 0 && res.Msg.Duplicate[0]}}, nil
		})

	type queueIDsIn struct {
		ID   string `path:"id"`
		Body struct {
			IDs    []string `json:"ids,omitempty" maxItems:"1000" doc:"The messages; requeue with none: every dead letter."`
			Reason string   `json:"reason,omitempty" maxLength:"1000" doc:"Move to dead letters: why, kept on the messages."`
		}
	}
	type QueueCount struct {
		Count uint64 `json:"count"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "requeue-queue-resource", Method: http.MethodPost, Path: "/v1/queues/{id}/requeue", Tags: tags,
		Summary: "Retry dead letters", Description: "Moves dead messages (ids; none: all of them) back to ready with their attempts reset. Fix what made them fail first. Audited."},
		func(ctx context.Context, in *queueIDsIn) (*struct{ Body QueueCount }, error) {
			_, pr, _, q, err := s.queueRes(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, err
			}
			ids := in.Body.IDs
			var n uint64
			for {
				if len(in.Body.IDs) == 0 { // every dead letter, a page at a time
					page, err := q.Backend.Peek(ctx, connect.NewRequest(&queuev1.PeekRequest{Queue: q.StoreName(), State: queuev1.State_STATE_DEAD, Limit: 1000}))
					if err != nil {
						return nil, s.queueFail(err)
					}
					ids = ids[:0]
					for _, m := range page.Msg.Messages {
						ids = append(ids, m.Id)
					}
				}
				if len(ids) == 0 {
					break
				}
				res, err := q.Backend.Requeue(ctx, connect.NewRequest(&queuev1.RequeueRequest{Queue: q.StoreName(), Ids: ids}))
				if err != nil {
					return nil, s.queueFail(err)
				}
				n += res.Msg.Requeued
				if len(in.Body.IDs) > 0 || res.Msg.Requeued == 0 {
					break
				}
			}
			if err := s.queueAudit(ctx, pr, q, "queue.requeued", map[string]any{"count": n, "ids": in.Body.IDs}); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body QueueCount }{QueueCount{n}}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "dead-letter-queue-resource-messages", Method: http.MethodPost, Path: "/v1/queues/{id}/dead-letter", Tags: tags,
		Summary: "Move messages to the dead letters", Description: "Stops delivering them (a poison message), keeping them to inspect or retry later. A consumer holding one gets a stale receipt. Audited."},
		func(ctx context.Context, in *queueIDsIn) (*struct{ Body QueueCount }, error) {
			_, pr, _, q, err := s.queueRes(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, err
			}
			if len(in.Body.IDs) == 0 {
				return nil, problem(http.StatusBadRequest, "invalid", "No messages", "Name the messages to move (ids), from Peek.")
			}
			reason := in.Body.Reason
			if reason == "" {
				reason = "moved to the dead letters by hand"
			}
			res, err := q.Backend.Kill(ctx, connect.NewRequest(&queuev1.KillRequest{Queue: q.StoreName(), Ids: in.Body.IDs, Reason: reason}))
			if err != nil {
				return nil, s.queueFail(err)
			}
			if err := s.queueAudit(ctx, pr, q, "queue.dead_lettered", map[string]any{"count": res.Msg.Killed, "ids": in.Body.IDs, "reason": reason}); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body QueueCount }{QueueCount{res.Msg.Killed}}, nil
		})

	type queuePurgeIn struct {
		ID   string `path:"id"`
		Body struct {
			State   string `json:"state,omitempty" enum:"ready,dead," doc:"Only these; empty: every message, in flight too."`
			Confirm string `json:"confirm" doc:"The queue's name: a purge cannot be undone."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "purge-queue-resource", Method: http.MethodPost, Path: "/v1/queues/{id}/purge", Tags: tags,
		Summary: "Delete a queue's messages", Description: "Cannot be undone, so confirm must repeat the queue's name. Consumers holding a purged message get gone on ack (not an error). Audited."},
		func(ctx context.Context, in *queuePurgeIn) (*struct{ Body QueueCount }, error) {
			_, pr, _, q, err := s.queueRes(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, err
			}
			if in.Body.Confirm != q.Name {
				return nil, problem(http.StatusBadRequest, "confirm_required", "Confirm the purge",
					fmt.Sprintf("A purge deletes messages of %s for good. Type the queue's name to confirm: \"confirm\": %q.", q.Name, q.Name))
			}
			res, err := q.Backend.Purge(ctx, connect.NewRequest(&queuev1.PurgeRequest{Queue: q.StoreName(), State: queueStates[in.Body.State]}))
			if err != nil {
				return nil, s.queueFail(err)
			}
			if err := s.queueAudit(ctx, pr, q, "queue.purged", map[string]any{"count": res.Msg.Deleted, "state": in.Body.State}); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body QueueCount }{QueueCount{res.Msg.Deleted}}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "queue-resource-metrics", Method: http.MethodGet, Path: "/v1/queues/{id}/metrics", Tags: tags,
		Summary: "A queue's recent samples", Description: "Depth, oldest age and rates, oldest first, every queue.metrics.interval for the last queue.metrics.points samples. Live: queue.stats events on the environment's topic."},
		func(ctx context.Context, in *queueIDIn) (*struct{ Body []queues.Sample }, error) {
			_, _, _, q, err := s.queueRes(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, err
			}
			l := s.qr.svc.Samples(q.ID)
			if l == nil {
				l = []queues.Sample{}
			}
			return &struct{ Body []queues.Sample }{l}, nil
		})

	type QueueConnection struct {
		URL          string `json:"url"`
		Token        string `json:"token" doc:"May publish and consume (QUEUE_TOKEN)."`
		PublishToken string `json:"publishToken" doc:"May only publish (QUEUE_PUBLISH_TOKEN)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "queue-resource-connection", Method: http.MethodGet, Path: "/v1/queues/{id}/connection", Tags: tags,
		Summary: "A queue's address and tokens", Description: "For a client outside Kild. Services connected on the canvas get them as variables. Needs manage permission; audited."},
		func(ctx context.Context, in *queueIDIn) (*struct{ Body QueueConnection }, error) {
			e, pr, _, q, err := s.queueRes(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, err
			}
			if len(s.qr.root.Secret) == 0 {
				return nil, problem(http.StatusServiceUnavailable, "unavailable", "Tokens are not ready", "The data API's signing key did not load at start; the server log says why. Restart Kild after fixing it.")
			}
			k := dataapi.EnvKey(s.qr.root, e.ID)
			out := QueueConnection{URL: s.queueURL(pr.ID, q.ID), Token: dataapi.Mint(k, q.ID, q.Config.TokenGeneration, []string{dataapi.VerbPublish, dataapi.VerbConsume}),
				PublishToken: dataapi.Mint(k, q.ID, q.Config.TokenGeneration, []string{dataapi.VerbPublish})}
			if err := s.queueAudit(ctx, pr, q, "queue.token_read", nil); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body QueueConnection }{out}, nil
		})

	type queueRotateIn struct {
		ID   string `path:"id"`
		Body struct {
			Confirm  string `json:"confirm" doc:"The queue's name: every token it has stops working at once."`
			Redeploy bool   `json:"redeploy,omitempty" doc:"Redeploy the services that reference it, so they get the new token."`
		}
	}
	type QueueRotation struct {
		Generation int64    `json:"generation"`
		Redeployed []string `json:"redeployed" doc:"Services redeployed with the new token."`
		Connected  []string `json:"connected" doc:"Services that reference the queue; until redeployed they get 401."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "rotate-queue-resource-tokens", Method: http.MethodPost, Path: "/v1/queues/{id}/rotate", Tags: tags,
		Summary: "Rotate a queue's tokens", Description: "Revokes every token of the queue at once (they get 401) by moving it to a new token generation, written as a new revision. Services that reference it need a redeploy; redeploy does it. Audited."},
		func(ctx context.Context, in *queueRotateIn) (*struct{ Body QueueRotation }, error) {
			e, pr, _, q, err := s.queueRes(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, err
			}
			if in.Body.Confirm != q.Name {
				return nil, problem(http.StatusBadRequest, "confirm_required", "Confirm the rotation",
					fmt.Sprintf("Rotating revokes every token of %s at once. Type the queue's name to confirm: \"confirm\": %q.", q.Name, q.Name))
			}
			out := QueueRotation{Redeployed: []string{}, Connected: []string{}}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				rev, err := tx.GetRevision(ctx, e.ID, 0)
				if err != nil {
					return err
				}
				doc := rev.Document
				r := doc.Resources[q.ID]
				if r == nil {
					return fmt.Errorf("queue %s: %w", q.ID, store.ErrNotFound)
				}
				var sp map[string]any
				if err := json.Unmarshal(r.Spec, &sp); err != nil || sp == nil {
					sp = map[string]any{}
				}
				cfg, _ := sp["config"].(map[string]any)
				if cfg == nil {
					cfg = map[string]any{}
				}
				out.Generation = queues.ConfigOf(r).TokenGeneration + 1
				cfg["tokenGeneration"] = out.Generation
				sp["config"] = cfg
				nr := *r
				if nr.Spec, err = json.Marshal(sp); err != nil {
					return err
				}
				doc.Resources[q.ID] = &nr
				nrev, err := tx.AppendRevision(ctx, e.ID, rev.Number, doc, "Rotated the tokens of queue "+q.Name)
				if err != nil {
					return err
				}
				refs := vars.NewResolver(doc)
				for id, sr := range doc.Resources {
					if sr == nil || !deployable(sr.Kind) {
						continue
					}
					for _, ref := range refs.References(id) {
						if ref != q.ID {
							continue
						}
						out.Connected = append(out.Connected, sr.Name)
						if in.Body.Redeploy {
							if _, err := s.createDeployment(ctx, tx, e, nrev.Number, doc, id, "Queue "+q.Name+" rotated its tokens: redeploy"); err != nil {
								return err
							}
							out.Redeployed = append(out.Redeployed, sr.Name)
						}
						break
					}
				}
				return audit.Record(ctx, tx, audit.Entry{Action: "queue.tokens_rotated", TargetKind: "queue", TargetID: q.ID, TargetName: q.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
					Meta: map[string]any{"generation": out.Generation, "redeployed": out.Redeployed}})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body QueueRotation }{out}, nil
		})
}
