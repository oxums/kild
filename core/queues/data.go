package queues

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/queue"
	queuev1 "github.com/lu2000luk/kild/gen/kild/queue/v1"
)

// The queue routes of the data API (D252), under /v1/data/queues/{id}/.
// sdk/queue has the clients; site docs/guides/queues.md the reference.

// Register adds the queue routes to the data API.
func (s *Service) Register(d *dataapi.Server) {
	d.Handle("queues", http.MethodPost, "messages", dataapi.VerbPublish, s.dataPublish)
	d.Handle("queues", http.MethodPost, "batch", dataapi.VerbPublish, s.dataBatch)
	d.Handle("queues", http.MethodPost, "pull", dataapi.VerbConsume, s.dataPull)
	d.Handle("queues", http.MethodPost, "ack", dataapi.VerbConsume, s.dataAck)
	d.Handle("queues", http.MethodPost, "nack", dataapi.VerbConsume, s.dataNack)
	d.Handle("queues", http.MethodPost, "extend", dataapi.VerbConsume, s.dataExtend)
	d.Handle("queues", http.MethodGet, "", dataapi.VerbConsume, s.dataStats)
}

// queueFor resolves the queue a checked token named.
func (s *Service) queueFor(w http.ResponseWriter, r *http.Request, res dataapi.Resource) *Queue {
	if !Flag.On(s.cfg, chain(res.Project, res.Env)) {
		dataapi.Problem(w, http.StatusNotFound, "feature_off", "Queues are turned off",
			"An admin turned flags.queues off for this project or instance. Turn it on: kild config set flags.queues true.")
		return nil
	}
	q, err := s.Get(r.Context(), res.ID)
	if err != nil {
		s.writeErr(w, r, err)
		return nil
	}
	return q
}

// call runs a store call; a queue whose storage is not made yet (its
// revision's reconcile has not run) is made once and the call retried.
func call[T any](ctx context.Context, s *Service, q *Queue, f func() (*connect.Response[T], error)) (*connect.Response[T], error) {
	res, err := f()
	if connect.CodeOf(err) == connect.CodeNotFound {
		if rerr := s.Reconcile(ctx, q.Env); rerr == nil {
			res, err = f()
		}
	}
	return res, err
}

// writeErr turns a store error into a problem that says what, why and the fix.
func (s *Service) writeErr(w http.ResponseWriter, r *http.Request, err error) {
	msg := Message(err)
	switch {
	case errors.Is(err, ErrNotQueue):
		dataapi.Problem(w, http.StatusNotFound, "not_found", "No such queue", "The token's resource is not a queue in its environment's head revision. Connect the service to the queue again and redeploy it.")
	case errors.Is(err, ErrNoStore):
		dataapi.Problem(w, http.StatusServiceUnavailable, "store_unavailable", "Queue store unavailable", msg)
	case r.Context().Err() != nil:
		// the client left; nothing to tell
	default:
		switch connect.CodeOf(err) {
		case connect.CodeInvalidArgument:
			dataapi.Problem(w, http.StatusBadRequest, "invalid", "Invalid request", msg)
		case connect.CodeNotFound:
			dataapi.Problem(w, http.StatusServiceUnavailable, "not_ready", "The queue is not ready yet", "Kild is still creating this queue's storage ("+msg+"). Retry in a moment.")
		case connect.CodeFailedPrecondition:
			dataapi.Problem(w, http.StatusConflict, "stale_receipt", "The lease is gone", msg)
		case connect.CodeResourceExhausted:
			dataapi.Problem(w, http.StatusInsufficientStorage, "queue_full", "The queue is full", msg)
		case connect.CodeUnavailable, connect.CodeDeadlineExceeded:
			w.Header().Set("Retry-After", "1")
			dataapi.Problem(w, http.StatusServiceUnavailable, "store_unavailable", "Queue store unavailable", msg)
		default:
			s.log.Warn("queue data API", "path", r.URL.Path, "err", err)
			dataapi.Problem(w, http.StatusInternalServerError, "internal", "Queue error", msg)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client may have left
}

func readErr(w http.ResponseWriter, err error) {
	if dataapi.MaxBodyError(err) {
		dataapi.Problem(w, http.StatusRequestEntityTooLarge, "too_large", "Request too large",
			"The body is over dataapi.body.max_bytes. Send fewer messages per batch, put large payloads in a bucket and send their key, or raise the setting.")
		return
	}
	dataapi.Problem(w, http.StatusBadRequest, "invalid", "Could not read the body", err.Error())
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.ContentLength == 0 {
		return true // every field is optional where a body is
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		if dataapi.MaxBodyError(err) {
			readErr(w, err)
			return false
		}
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "The body is not valid JSON", err.Error()+". Send a JSON object as in the data API reference.")
		return false
	}
	return true
}

func headerInt(r *http.Request, name string) (int64, error) {
	v := strings.TrimSpace(r.Header.Get(name))
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("header %s: %q is not a whole number of 0 or more", name, v)
	}
	return n, nil
}

// POST /messages: the raw body is one message.
func (s *Service) dataPublish(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	q := s.queueFor(w, r, res)
	if q == nil {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		readErr(w, err)
		return
	}
	m := &queuev1.OutMessage{Body: body, ContentType: r.Header.Get("Content-Type"), Group: r.Header.Get("Kild-Group"), DedupId: r.Header.Get("Kild-Dedup-Id")}
	if m.ContentType == "" {
		m.ContentType = "application/octet-stream"
	}
	delay, err := headerInt(r, "Kild-Delay")
	if err == nil && r.Header.Get("Kild-Delay") != "" {
		m.DelayMs = delay
		if delay == 0 {
			m.DelayMs = -1 // an explicit 0: no delay, not the queue's default
		}
	}
	var att int64
	if err == nil {
		att, err = headerInt(r, "Kild-Max-Attempts")
	}
	if err != nil {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Bad header", err.Error())
		return
	}
	m.MaxAttempts = u32(min(att, 1_000_000))
	out, err := call(r.Context(), s, q, func() (*connect.Response[queuev1.PublishResponse], error) {
		return q.Backend.Publish(r.Context(), connect.NewRequest(&queuev1.PublishRequest{Queue: q.StoreName(), Messages: []*queuev1.OutMessage{m}}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	dup := len(out.Msg.Duplicate) > 0 && out.Msg.Duplicate[0]
	writeJSON(w, http.StatusCreated, map[string]any{"id": out.Msg.Ids[0], "duplicate": dup})
}

type batchIn struct {
	Messages []struct {
		Body        json.RawMessage `json:"body"`
		Data        *string         `json:"data"`
		ContentType string          `json:"contentType"`
		Group       string          `json:"group"`
		DedupID     string          `json:"dedupId"`
		DelayMs     *int64          `json:"delayMs"`
		MaxAttempts uint32          `json:"maxAttempts"`
	} `json:"messages"`
}

// POST /batch: several messages, all stored or none.
func (s *Service) dataBatch(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	q := s.queueFor(w, r, res)
	if q == nil {
		return
	}
	var in batchIn
	if !decode(w, r, &in) {
		return
	}
	limit := queue.SetMaxBatch.Get(s.cfg, config.Instance)
	if len(in.Messages) == 0 || len(in.Messages) > limit {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Wrong number of messages",
			fmt.Sprintf("A batch holds 1 to %d messages (queue.send.max_batch); this one has %d. Split it, or raise the setting.", limit, len(in.Messages)))
		return
	}
	msgs := make([]*queuev1.OutMessage, len(in.Messages))
	for i, m := range in.Messages {
		o := &queuev1.OutMessage{ContentType: m.ContentType, Group: m.Group, DedupId: m.DedupID, MaxAttempts: m.MaxAttempts}
		switch {
		case m.Data != nil && len(m.Body) > 0:
			dataapi.Problem(w, http.StatusBadRequest, "invalid", "Body and data both set", fmt.Sprintf("Message %d sets body and data: use body for a JSON value, data for base64 bytes.", i))
			return
		case m.Data != nil:
			b, err := base64.StdEncoding.DecodeString(*m.Data)
			if err != nil {
				dataapi.Problem(w, http.StatusBadRequest, "invalid", "Bad base64", fmt.Sprintf("Message %d: data is not standard base64 (%v).", i, err))
				return
			}
			o.Body = b
			if o.ContentType == "" {
				o.ContentType = "application/octet-stream"
			}
		case len(m.Body) > 0:
			o.Body = m.Body
			if o.ContentType == "" {
				o.ContentType = "application/json"
			}
		default:
			dataapi.Problem(w, http.StatusBadRequest, "invalid", "Empty message", fmt.Sprintf("Message %d has neither body (a JSON value) nor data (base64).", i))
			return
		}
		if m.DelayMs != nil {
			o.DelayMs = *m.DelayMs
			if o.DelayMs == 0 {
				o.DelayMs = -1
			}
			if o.DelayMs < -1 {
				dataapi.Problem(w, http.StatusBadRequest, "invalid", "Negative delay", fmt.Sprintf("Message %d: delayMs is %d; use 0 or more.", i, *m.DelayMs))
				return
			}
		}
		msgs[i] = o
	}
	out, err := call(r.Context(), s, q, func() (*connect.Response[queuev1.PublishResponse], error) {
		return q.Backend.Publish(r.Context(), connect.NewRequest(&queuev1.PublishRequest{Queue: q.StoreName(), Messages: msgs}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	dup := out.Msg.Duplicate
	if len(dup) != len(out.Msg.Ids) {
		dup = make([]bool, len(out.Msg.Ids))
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ids": out.Msg.Ids, "duplicate": dup})
}

// WireMessage is a pulled message on the wire.
type WireMessage struct {
	ID           string                   `json:"id"`
	Receipt      string                   `json:"receipt,omitempty"`
	Body         json.RawMessage          `json:"body,omitempty"`
	Data         string                   `json:"data,omitempty"`
	ContentType  string                   `json:"contentType"`
	Group        string                   `json:"group,omitempty"`
	Attempts     uint32                   `json:"attempts"`
	MaxAttempts  uint32                   `json:"maxAttempts"`
	CreatedAt    int64                    `json:"createdAt"`
	VisibleUntil int64                    `json:"visibleUntil"`
	Attributes   map[string]WireAttribute `json:"attributes,omitempty"`
}

// WireAttribute is one message attribute (sent through the SQS front): text
// as value, a Binary one as base64 data.
type WireAttribute struct {
	Type  string `json:"type"`
	Value string `json:"value,omitempty"`
	Data  string `json:"data,omitempty"`
}

func wireAttributes(in map[string]*queuev1.Attribute) map[string]WireAttribute {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]WireAttribute, len(in))
	for name, a := range in {
		if strings.HasPrefix(a.GetType(), "Binary") {
			out[name] = WireAttribute{Type: a.GetType(), Data: base64.StdEncoding.EncodeToString(a.GetValue())}
		} else {
			out[name] = WireAttribute{Type: a.GetType(), Value: string(a.GetValue())}
		}
	}
	return out
}

// Wire encodes a message: a JSON body as JSON, any other body as base64 data.
func Wire(m *queuev1.Message) WireMessage {
	out := WireMessage{ID: m.Id, Receipt: m.Receipt, ContentType: m.ContentType, Group: m.Group, Attempts: m.Attempts, MaxAttempts: m.MaxAttempts,
		CreatedAt: m.CreatedAtMs, VisibleUntil: m.VisibleAtMs, Attributes: wireAttributes(m.Attributes)}
	if mt, _, _ := mime.ParseMediaType(m.ContentType); (mt == "application/json" || strings.HasSuffix(mt, "+json")) && json.Valid(m.Body) {
		out.Body = m.Body
	} else {
		out.Data = base64.StdEncoding.EncodeToString(m.Body)
	}
	return out
}

func clientOf(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ua := r.UserAgent()
	if len(ua) > 80 {
		ua = ua[:80]
	}
	if ua == "" {
		return host
	}
	return host + " · " + ua
}

// POST /pull: lease up to max messages, waiting up to waitMs for one.
func (s *Service) dataPull(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	q := s.queueFor(w, r, res)
	if q == nil {
		return
	}
	var in struct {
		Max          int   `json:"max"`
		VisibilityMs int64 `json:"visibilityMs"`
		WaitMs       int64 `json:"waitMs"`
	}
	if !decode(w, r, &in) {
		return
	}
	ch := chain(q.Project, q.Env)
	if limit := SetMaxPull.Get(s.cfg, ch); in.Max < 0 || in.Max > limit {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Too many messages asked for",
			fmt.Sprintf("max is %d; one pull returns 1 to %d (queue.pull.max_messages).", in.Max, limit))
		return
	}
	if in.VisibilityMs < 0 || in.WaitMs < 0 {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Negative time", "visibilityMs and waitMs are 0 or more milliseconds.")
		return
	}
	wait := min(in.WaitMs, SetMaxWait.Get(s.cfg, ch).Milliseconds())
	if wait > 0 {
		release, ok := s.waiter()
		if !ok {
			w.Header().Set("Retry-After", "1")
			dataapi.Problem(w, http.StatusTooManyRequests, "too_many_waiters", "Too many waiting pulls",
				fmt.Sprintf("This server already holds %d waiting pulls (queue.pull.max_waiters). Retry in a second, pull with a shorter waitMs, or raise the setting.", SetMaxWaiters.Get(s.cfg, config.Instance)))
			return
		}
		defer release()
	}
	defer s.Seen(q.ID, clientOf(r), wait > 0)()
	out, err := call(r.Context(), s, q, func() (*connect.Response[queuev1.PullResponse], error) {
		return q.Backend.Pull(r.Context(), connect.NewRequest(&queuev1.PullRequest{Queue: q.StoreName(), Max: u32(int64(max(in.Max, 1))), VisibilityMs: u32(in.VisibilityMs), WaitMs: u32(wait)}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	msgs := make([]WireMessage, len(out.Msg.Messages))
	for i, m := range out.Msg.Messages {
		msgs[i] = Wire(m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

// waiter takes one of queue.pull.max_waiters slots.
func (s *Service) waiter() (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiters >= SetMaxWaiters.Get(s.cfg, config.Instance) {
		return nil, false
	}
	s.waiters++
	return func() { s.mu.Lock(); s.waiters--; s.mu.Unlock() }, true
}

var ackNames = map[queuev1.AckStatus]string{queuev1.AckStatus_ACK_STATUS_ACKED: "acked", queuev1.AckStatus_ACK_STATUS_GONE: "gone", queuev1.AckStatus_ACK_STATUS_STALE: "stale"}

// POST /ack: delete delivered messages. Gone counts as done; stale is a 409.
func (s *Service) dataAck(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	q := s.queueFor(w, r, res)
	if q == nil {
		return
	}
	var in struct {
		Receipts []string `json:"receipts"`
	}
	if !decode(w, r, &in) {
		return
	}
	if len(in.Receipts) == 0 || len(in.Receipts) > SetMaxPull.Get(s.cfg, chain(q.Project, q.Env)) {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Wrong number of receipts", "Send 1 to queue.pull.max_messages receipts, from the messages a pull returned.")
		return
	}
	out, err := call(r.Context(), s, q, func() (*connect.Response[queuev1.AckResponse], error) {
		return q.Backend.Ack(r.Context(), connect.NewRequest(&queuev1.AckRequest{Queue: q.StoreName(), Receipts: in.Receipts}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	results := make([]string, len(in.Receipts))
	status := http.StatusOK
	for i := range results {
		results[i] = "acked"
		if i < len(out.Msg.Statuses) {
			results[i] = ackNames[out.Msg.Statuses[i]]
		}
		if results[i] == "stale" {
			status = http.StatusConflict
		}
	}
	body := map[string]any{"results": results}
	if status == http.StatusConflict {
		body["status"], body["code"], body["title"] = status, "stale_receipt", "Some messages were delivered again"
		body["detail"] = "Their lease ran out before the ack, so another consumer may be working on them; the results say which. Ack sooner, extend the lease while working (POST /extend), or raise the queue's visibility timeout."
	}
	writeJSON(w, status, body)
}

// POST /nack: give a message back for a retry (or the dead letters).
func (s *Service) dataNack(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	q := s.queueFor(w, r, res)
	if q == nil {
		return
	}
	var in struct {
		Receipt string `json:"receipt"`
		DelayMs *int64 `json:"delayMs"`
		Error   string `json:"error"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Receipt == "" {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "No receipt", "Send the receipt of the message to give back, from the pull that returned it.")
		return
	}
	delay := int64(-1)
	if in.DelayMs != nil {
		if *in.DelayMs < 0 {
			dataapi.Problem(w, http.StatusBadRequest, "invalid", "Negative delay", "delayMs is 0 or more; leave it out for the queue's backoff.")
			return
		}
		delay = *in.DelayMs
	}
	if len(in.Error) > 4096 {
		in.Error = in.Error[:4096]
	}
	out, err := call(r.Context(), s, q, func() (*connect.Response[queuev1.NackResponse], error) {
		return q.Backend.Nack(r.Context(), connect.NewRequest(&queuev1.NackRequest{Queue: q.StoreName(), Receipt: in.Receipt, DelayMs: delay, Error: in.Error}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dead": out.Msg.Dead, "gone": out.Msg.Gone})
}

// POST /extend: keep a lease longer.
func (s *Service) dataExtend(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	q := s.queueFor(w, r, res)
	if q == nil {
		return
	}
	var in struct {
		Receipt      string `json:"receipt"`
		VisibilityMs int64  `json:"visibilityMs"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Receipt == "" || in.VisibilityMs <= 0 {
		dataapi.Problem(w, http.StatusBadRequest, "invalid", "Receipt and visibilityMs needed", "Send the message's receipt and how many more milliseconds you need it, e.g. {\"receipt\":\"…\",\"visibilityMs\":30000}.")
		return
	}
	out, err := call(r.Context(), s, q, func() (*connect.Response[queuev1.ExtendResponse], error) {
		return q.Backend.Extend(r.Context(), connect.NewRequest(&queuev1.ExtendRequest{Queue: q.StoreName(), Receipt: in.Receipt, VisibilityMs: u32(in.VisibilityMs)}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"visibleUntil": out.Msg.VisibleAtMs})
}

// GET /: depth and the oldest message's age.
func (s *Service) dataStats(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
	q := s.queueFor(w, r, res)
	if q == nil {
		return
	}
	out, err := call(r.Context(), s, q, func() (*connect.Response[queuev1.StatsResponse], error) {
		return q.Backend.Stats(r.Context(), connect.NewRequest(&queuev1.StatsRequest{Queue: q.StoreName()}))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	smp := SampleOf(s.now(), out.Msg, nil)
	writeJSON(w, http.StatusOK, map[string]any{"ready": smp.Ready, "inflight": smp.Inflight, "dead": smp.Dead, "delayed": smp.Delayed, "oldestReadyMs": smp.OldestAgeMs})
}
