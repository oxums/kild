package queue

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Defaults. Each one can be changed with the matching option.
const (
	// DefaultRequestTimeout bounds every request except Pull.
	DefaultRequestTimeout = 30 * time.Second
	// DefaultPullGrace is added to the long-poll wait to get the HTTP timeout of a Pull.
	DefaultPullGrace = 10 * time.Second
)

// Client talks to one Kild queue. It is safe for concurrent use.
type Client struct {
	url            string
	token          string
	hc             *http.Client
	requestTimeout time.Duration
	pullGrace      time.Duration
}

// Option customises a Client.
type Option func(*Client)

// WithHTTPClient replaces the http.Client (proxies, TLS, tracing). Timeouts are applied per request with a
// context, so leave http.Client.Timeout at zero.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.hc = h } }

// WithRequestTimeout sets the timeout of every request except Pull (default DefaultRequestTimeout).
func WithRequestTimeout(d time.Duration) Option { return func(c *Client) { c.requestTimeout = d } }

// WithPullGrace sets how much longer than the long-poll wait a Pull may take (default DefaultPullGrace).
func WithPullGrace(d time.Duration) Option { return func(c *Client) { c.pullGrace = d } }

// New builds a client for the queue URL (".../v1/data/queues/<id>") and a token ("kdt_...").
func New(url, token string, opts ...Option) (*Client, error) {
	url = strings.TrimRight(strings.TrimSpace(url), "/")
	if url == "" {
		return nil, errors.New("queue: the queue url is empty; pass the value of QUEUE_URL (or <NAME>_QUEUE_URL)")
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("queue: the queue token is empty; pass the value of QUEUE_TOKEN (or <NAME>_QUEUE_TOKEN)")
	}
	c := &Client{
		url: url, token: strings.TrimSpace(token), hc: &http.Client{},
		requestTimeout: DefaultRequestTimeout, pullGrace: DefaultPullGrace,
	}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// EnvNames returns the two variable names FromEnv reads for a queue name, the rule Connect uses (D272,
// pinned by sdk/envnames.json): every run of characters other than ASCII letters and digits becomes one "_",
// the rest is upper-cased, a trailing "_QUEUE" is dropped, and a prefix that starts with a digit or with
// KILD gets "Q_" in front. "orders" and "orders_queue" give ORDERS_QUEUE_URL and ORDERS_QUEUE_TOKEN; the
// empty name gives QUEUE_URL and QUEUE_TOKEN.
func EnvNames(name string) (urlVar, tokenVar string) {
	p := envPrefix(name, "QUEUE", "Q")
	if p != "" {
		p += "_"
	}
	return p + "QUEUE_URL", p + "QUEUE_TOKEN"
}

func envPrefix(name, word, short string) string {
	var b strings.Builder
	gap := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case 'a' <= c && c <= 'z':
			c -= 'a' - 'A'
		case 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		default:
			gap = true
			continue
		}
		if gap && b.Len() > 0 {
			b.WriteByte('_')
		}
		gap = false
		b.WriteByte(c)
	}
	p := b.String()
	if p == word {
		p = ""
	} else {
		p = strings.TrimSuffix(p, "_"+word)
	}
	if p != "" && (p[0] >= '0' && p[0] <= '9' || p == "KILD" || strings.HasPrefix(p, "KILD_")) {
		p = short + "_" + p
	}
	return p
}

// FromEnv builds a client from the variables Kild sets when the canvas connects a service to a queue.
func FromEnv(name string, opts ...Option) (*Client, error) {
	uv, tv := EnvNames(name)
	u, t := os.Getenv(uv), os.Getenv(tv)
	for _, m := range [][2]string{{uv, u}, {tv, t}} {
		if strings.TrimSpace(m[1]) == "" {
			return nil, fmt.Errorf("queue: the environment variable %s is not set; connect this service to the queue on the Kild canvas, then redeploy it so the variable is injected", m[0])
		}
	}
	return New(u, t, opts...)
}

// Error is returned for every non-2xx answer (an application/problem+json document from Kild).
type Error struct {
	Status     int
	Code       string
	Title      string
	Detail     string
	RetryAfter time.Duration // from the Retry-After header, zero when absent
}

func (e *Error) Error() string {
	s := fmt.Sprintf("queue: http %d", e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Title != "" {
		s += ": " + e.Title
	}
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	return s
}

// IsStale reports whether err is a 409 (stale receipt or lapsed lease): the message went to someone else.
func IsStale(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusConflict
}

// PublishOptions are the optional properties of a published message.
type PublishOptions struct {
	ContentType string        // default: application/json for JSON values, text/plain for strings, application/octet-stream for bytes
	Group       string        // ordering key: messages of one group are delivered one at a time, in order
	DedupID     string        // duplicate suppression within the queue's dedup window
	Delay       time.Duration // hold the message back this long
	MaxAttempts int           // 0 = the queue's default
}

// PublishResult is the answer for one message.
type PublishResult struct {
	ID        string
	Duplicate bool
}

// Outgoing is one entry of PublishBatch. Body is []byte, string, json.RawMessage or any JSON-encodable value.
type Outgoing struct {
	Body any
	PublishOptions
}

// encodeBody turns a Go value into raw bytes plus its default content type.
func encodeBody(body any) ([]byte, string, error) {
	switch v := body.(type) {
	case []byte:
		return v, "application/octet-stream", nil
	case string:
		return []byte(v), "text/plain; charset=utf-8", nil
	case json.RawMessage:
		return v, "application/json", nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, "", fmt.Errorf("queue: the message body cannot be encoded as JSON: %w; pass []byte or string to send it as is", err)
		}
		return b, "application/json", nil
	}
}

// Publish stores one message.
func (c *Client) Publish(ctx context.Context, body any, o PublishOptions) (PublishResult, error) {
	raw, ct, err := encodeBody(body)
	if err != nil {
		return PublishResult{}, err
	}
	if o.ContentType != "" {
		ct = o.ContentType
	}
	h := http.Header{"Content-Type": {ct}}
	if o.Group != "" {
		h.Set("Kild-Group", o.Group)
	}
	if o.DedupID != "" {
		h.Set("Kild-Dedup-Id", o.DedupID)
	}
	if o.Delay > 0 {
		h.Set("Kild-Delay", strconv.FormatInt(o.Delay.Milliseconds(), 10))
	}
	if o.MaxAttempts > 0 {
		h.Set("Kild-Max-Attempts", strconv.Itoa(o.MaxAttempts))
	}
	var out struct {
		ID        string `json:"id"`
		Duplicate bool   `json:"duplicate"`
	}
	if _, err := c.do(ctx, http.MethodPost, "/messages", h, raw, c.requestTimeout, &out); err != nil {
		return PublishResult{}, err
	}
	return PublishResult{ID: out.ID, Duplicate: out.Duplicate}, nil
}

// PublishBatch stores all messages or none. The results are in the order of the input.
func (c *Client) PublishBatch(ctx context.Context, msgs []Outgoing) ([]PublishResult, error) {
	if len(msgs) == 0 {
		return nil, nil
	}
	items := make([]map[string]any, len(msgs))
	for i, m := range msgs {
		it := map[string]any{}
		switch v := m.Body.(type) {
		case []byte:
			it["data"] = base64.StdEncoding.EncodeToString(v)
			it["contentType"] = "application/octet-stream"
		case string:
			it["data"] = base64.StdEncoding.EncodeToString([]byte(v))
			it["contentType"] = "text/plain; charset=utf-8"
		default:
			raw, _, err := encodeBody(v)
			if err != nil {
				return nil, fmt.Errorf("queue: batch message %d: %w", i, err)
			}
			it["body"] = json.RawMessage(raw)
		}
		if m.ContentType != "" {
			it["contentType"] = m.ContentType
		}
		if m.Group != "" {
			it["group"] = m.Group
		}
		if m.DedupID != "" {
			it["dedupId"] = m.DedupID
		}
		if m.Delay > 0 {
			it["delayMs"] = m.Delay.Milliseconds()
		}
		if m.MaxAttempts > 0 {
			it["maxAttempts"] = m.MaxAttempts
		}
		items[i] = it
	}
	var out struct {
		IDs       []string `json:"ids"`
		Duplicate []bool   `json:"duplicate"`
	}
	if _, err := c.post(ctx, "/batch", map[string]any{"messages": items}, &out); err != nil {
		return nil, err
	}
	res := make([]PublishResult, len(out.IDs))
	for i, id := range out.IDs {
		res[i].ID = id
		if i < len(out.Duplicate) {
			res[i].Duplicate = out.Duplicate[i]
		}
	}
	return res, nil
}

// Message is one pulled message. Data holds the body bytes: the JSON text for application/json messages,
// the decoded payload otherwise.
type Message struct {
	ID           string
	Receipt      string
	Data         []byte
	ContentType  string
	Group        string
	Attempts     int
	MaxAttempts  int
	CreatedAt    time.Time
	VisibleUntil time.Time
}

// Text returns the body as a string.
func (m *Message) Text() string { return string(m.Data) }

// JSON decodes the body into v.
func (m *Message) JSON(v any) error {
	if err := json.Unmarshal(m.Data, v); err != nil {
		return fmt.Errorf("queue: message %s is not valid JSON (content type %q): %w", m.ID, m.ContentType, err)
	}
	return nil
}

type wireMessage struct {
	ID           string          `json:"id"`
	Receipt      string          `json:"receipt"`
	Body         json.RawMessage `json:"body"`
	Data         string          `json:"data"`
	ContentType  string          `json:"contentType"`
	Group        string          `json:"group"`
	Attempts     int             `json:"attempts"`
	MaxAttempts  int             `json:"maxAttempts"`
	CreatedAt    int64           `json:"createdAt"`
	VisibleUntil int64           `json:"visibleUntil"`
}

// PullOptions tune one Pull. Zero values leave the server defaults (max 1, the queue's visibility, no wait).
type PullOptions struct {
	Max        int           // 1..100
	Visibility time.Duration // how long the messages stay invisible to others
	Wait       time.Duration // long poll, 0..20s
}

// Pull fetches up to Max messages, waiting up to Wait for the first one. An empty slice means none arrived.
func (c *Client) Pull(ctx context.Context, o PullOptions) ([]*Message, error) {
	req := map[string]any{}
	if o.Max > 0 {
		req["max"] = o.Max
	}
	if o.Visibility > 0 {
		req["visibilityMs"] = o.Visibility.Milliseconds()
	}
	if o.Wait > 0 {
		req["waitMs"] = o.Wait.Milliseconds()
	}
	var out struct {
		Messages []wireMessage `json:"messages"`
	}
	if _, err := c.postT(ctx, "/pull", req, o.Wait+c.pullGrace, &out); err != nil {
		return nil, err
	}
	msgs := make([]*Message, len(out.Messages))
	for i, w := range out.Messages {
		m := &Message{
			ID: w.ID, Receipt: w.Receipt, ContentType: w.ContentType, Group: w.Group,
			Attempts: w.Attempts, MaxAttempts: w.MaxAttempts,
			CreatedAt: time.UnixMilli(w.CreatedAt), VisibleUntil: time.UnixMilli(w.VisibleUntil),
		}
		if len(w.Body) > 0 {
			m.Data = []byte(w.Body)
		} else if w.Data != "" {
			b, err := base64.StdEncoding.DecodeString(w.Data)
			if err != nil {
				return nil, fmt.Errorf("queue: message %s has a data field that is not valid base64: %w; this is a server bug, report it", w.ID, err)
			}
			m.Data = b
		}
		msgs[i] = m
	}
	return msgs, nil
}

// AckResult is the per-receipt outcome of Ack.
type AckResult string

const (
	// AckAcked: the message is done.
	AckAcked AckResult = "acked"
	// AckGone: already acked or purged; counts as success.
	AckGone AckResult = "gone"
	// AckStale: the lease ran out and the message was redelivered to someone else. It is NOT done.
	AckStale AckResult = "stale"
)

// Done reports whether the result means the message is finished (acked or gone).
func (r AckResult) Done() bool { return r == AckAcked || r == AckGone }

// Ack confirms messages. Stale receipts are reported in the results, not as an error.
func (c *Client) Ack(ctx context.Context, receipts ...string) ([]AckResult, error) {
	if len(receipts) == 0 {
		return nil, nil
	}
	var out struct {
		Results []AckResult `json:"results"`
	}
	raw, err := c.post(ctx, "/ack", map[string]any{"receipts": receipts}, &out)
	if err != nil {
		if IsStale(err) && json.Unmarshal(raw, &out) == nil && len(out.Results) > 0 {
			return out.Results, nil
		}
		return nil, err
	}
	return out.Results, nil
}

// NackOptions tune Nack.
type NackOptions struct {
	Delay *time.Duration // nil: the queue's backoff
	Error string         // recorded with the message, shown in the dead letters
}

// NackResult says what happened to the nacked message.
type NackResult struct {
	Dead bool // it ran out of attempts and moved to the dead letters
	Gone bool // it was already acked or purged
}

// Nack gives a message back for redelivery. A stale receipt is an *Error with status 409.
func (c *Client) Nack(ctx context.Context, receipt string, o NackOptions) (NackResult, error) {
	req := map[string]any{"receipt": receipt}
	if o.Delay != nil {
		req["delayMs"] = o.Delay.Milliseconds()
	}
	if o.Error != "" {
		req["error"] = o.Error
	}
	var out struct {
		Dead bool `json:"dead"`
		Gone bool `json:"gone"`
	}
	if _, err := c.post(ctx, "/nack", req, &out); err != nil {
		return NackResult{}, err
	}
	return NackResult{Dead: out.Dead, Gone: out.Gone}, nil
}

// Extend pushes the lease of a pulled message out by visibility from now and returns the new deadline.
// A lapsed or stale lease is an *Error with status 409.
func (c *Client) Extend(ctx context.Context, receipt string, visibility time.Duration) (time.Time, error) {
	var out struct {
		VisibleUntil int64 `json:"visibleUntil"`
	}
	if _, err := c.post(ctx, "/extend", map[string]any{"receipt": receipt, "visibilityMs": visibility.Milliseconds()}, &out); err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(out.VisibleUntil), nil
}

// Stats are the queue's counters.
type Stats struct {
	Ready         int   `json:"ready"`
	Inflight      int   `json:"inflight"`
	Dead          int   `json:"dead"`
	Delayed       int   `json:"delayed"`
	OldestReadyMs int64 `json:"oldestReadyMs"`
}

// Stats returns the counters of the queue.
func (c *Client) Stats(ctx context.Context) (Stats, error) {
	var s Stats
	_, err := c.do(ctx, http.MethodGet, "", nil, nil, c.requestTimeout, &s)
	return s, err
}

func (c *Client) post(ctx context.Context, path string, v any, out any) ([]byte, error) {
	return c.postT(ctx, path, v, c.requestTimeout, out)
}

func (c *Client) postT(ctx context.Context, path string, v any, timeout time.Duration, out any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("queue: cannot encode the request: %w", err)
	}
	return c.do(ctx, http.MethodPost, path, http.Header{"Content-Type": {"application/json"}}, b, timeout, out)
}

// do sends a request and returns the raw body; non-2xx answers become *Error (the raw body is still returned).
func (c *Client) do(ctx context.Context, method, path string, h http.Header, body []byte, timeout time.Duration, out any) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("queue: bad queue url %q: %w; it should look like https://kild.example.com/v1/data/queues/<id>", c.url, err)
	}
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("queue: request to %s failed: %w", c.url+path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("queue: reading the answer from %s failed: %w", c.url+path, err)
	}
	if resp.StatusCode/100 != 2 {
		return raw, parseError(resp, raw)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return raw, fmt.Errorf("queue: the answer from %s is not the expected JSON: %w; check that the url points at a Kild queue", c.url+path, err)
		}
	}
	return raw, nil
}

func parseError(resp *http.Response, raw []byte) *Error {
	e := &Error{Status: resp.StatusCode}
	var p struct {
		Code   string `json:"code"`
		Title  string `json:"title"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(raw, &p) == nil {
		e.Code, e.Title, e.Detail = p.Code, p.Title, p.Detail
	}
	if e.Title == "" && e.Detail == "" {
		e.Title = http.StatusText(resp.StatusCode)
		if s := strings.TrimSpace(string(raw)); s != "" && len(s) < 300 {
			e.Detail = s
		}
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if n, err := strconv.ParseFloat(ra, 64); err == nil && n >= 0 {
			e.RetryAfter = time.Duration(n * float64(time.Second))
		} else if t, err := http.ParseTime(ra); err == nil {
			e.RetryAfter = max(0, time.Until(t))
		}
	}
	return e
}
