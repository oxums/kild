package kv

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math/rand"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Defaults. Each one can be changed with the matching option.
const (
	// DefaultRequestTimeout bounds every attempt of every request except Watch.
	DefaultRequestTimeout = 30 * time.Second
	// DefaultRetries is how many times a request is retried after a 429, a 503 or a network error.
	DefaultRetries = 3
	// DefaultBackoffBase is the first retry delay; it doubles with jitter.
	DefaultBackoffBase = 500 * time.Millisecond
	// DefaultBackoffMax caps the retry delay (a Retry-After from the server is honoured as sent).
	DefaultBackoffMax = 30 * time.Second
	// DefaultWatchIdle is how long a watch waits without any byte (the server pings every 15 s) before it
	// reconnects.
	DefaultWatchIdle = 45 * time.Second
	// DefaultMaxResponse is the largest answer read into memory.
	DefaultMaxResponse = 256 << 20
)

var (
	// ErrNotFound matches (errors.Is) a 404 not_found: the key is missing or expired.
	ErrNotFound = errors.New("kv: key not found")
	// ErrVersionMismatch matches a 412 version_mismatch: IfVersion or IfAbsent did not hold. The *Error carries
	// CurrentVersion (0: the key is absent) and, for Bulk, Index.
	ErrVersionMismatch = errors.New("kv: version mismatch")
	// ErrTooOld matches a 410 too_old from Watch: the store no longer keeps changes that far back. List again
	// and watch from the version read before the list.
	ErrTooOld = errors.New("kv: watch position too old")
)

// Client talks to one Kild key-value store, in one namespace. It is safe for concurrent use.
type Client struct {
	url            string
	token          string
	ns             string
	hc             *http.Client
	requestTimeout time.Duration
	retries        int
	backoffBase    time.Duration
	backoffMax     time.Duration
	watchIdle      time.Duration
	maxResponse    int64
}

// Option customises a Client.
type Option func(*Client)

// WithHTTPClient replaces the http.Client (proxies, TLS, tracing). Timeouts are applied per request with a
// context, so leave http.Client.Timeout at zero (a Watch runs for as long as you read it).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.hc = h } }

// WithRequestTimeout sets the timeout of each attempt of every request except Watch.
func WithRequestTimeout(d time.Duration) Option { return func(c *Client) { c.requestTimeout = d } }

// WithRetries sets how many times a failed request is tried again (0 turns retries off).
func WithRetries(n int) Option { return func(c *Client) { c.retries = max(0, n) } }

// WithBackoff sets the first retry delay and its cap.
func WithBackoff(base, maxDelay time.Duration) Option {
	return func(c *Client) { c.backoffBase, c.backoffMax = base, maxDelay }
}

// WithWatchIdle sets how long a Watch waits without a byte before it reconnects.
func WithWatchIdle(d time.Duration) Option { return func(c *Client) { c.watchIdle = d } }

// WithMaxResponse sets the largest answer read into memory, in bytes.
func WithMaxResponse(n int64) Option { return func(c *Client) { c.maxResponse = n } }

// New builds a client for the store URL (".../v1/data/kv/<id>") and a token ("kdt_...").
func New(url, token string, opts ...Option) (*Client, error) {
	url = strings.TrimRight(strings.TrimSpace(url), "/")
	if url == "" {
		return nil, errors.New("kv: the store url is empty; pass the value of KV_URL (or <NAME>_KV_URL)")
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("kv: the store token is empty; pass the value of KV_TOKEN (or <NAME>_KV_TOKEN)")
	}
	c := &Client{
		url: url, token: strings.TrimSpace(token), hc: &http.Client{},
		requestTimeout: DefaultRequestTimeout, retries: DefaultRetries,
		backoffBase: DefaultBackoffBase, backoffMax: DefaultBackoffMax,
		watchIdle: DefaultWatchIdle, maxResponse: DefaultMaxResponse,
	}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// Namespace returns a client for another namespace of the same store ("" is the default namespace).
func (c *Client) Namespace(ns string) *Client {
	cp := *c
	cp.ns = ns
	return &cp
}

// EnvNames returns the two variable names FromEnv reads for a store name, the rule Connect uses (D272,
// pinned by sdk/envnames.json): every run of characters other than ASCII letters and digits becomes one "_",
// the rest is upper-cased, a trailing "_KV" is dropped, and a prefix that starts with a digit or with KILD
// gets "KV_" in front. "sessions" gives SESSIONS_KV_URL and SESSIONS_KV_TOKEN; the empty name gives KV_URL
// and KV_TOKEN.
func EnvNames(name string) (urlVar, tokenVar string) {
	p := envPrefix(name, "KV", "KV")
	if p != "" {
		p += "_"
	}
	return p + "KV_URL", p + "KV_TOKEN"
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

// FromEnv builds a client from the variables Kild sets when the canvas connects a service to a store.
func FromEnv(name string, opts ...Option) (*Client, error) {
	uv, tv := EnvNames(name)
	u, t := os.Getenv(uv), os.Getenv(tv)
	for _, m := range [][2]string{{uv, u}, {tv, t}} {
		if strings.TrimSpace(m[1]) == "" {
			return nil, fmt.Errorf("kv: the environment variable %s is not set; connect this service to the key-value store on the Kild canvas, then redeploy it so the variable is injected", m[0])
		}
	}
	return New(u, t, opts...)
}

// Error is returned for every non-2xx answer (an application/problem+json document from Kild).
type Error struct {
	Status         int
	Code           string
	Title          string
	Detail         string
	RetryAfter     time.Duration // from the Retry-After header, zero when absent
	CurrentVersion uint64        // 412 version_mismatch: the key's version now, 0 when it is absent
	Index          int           // 412 from Bulk: the op that failed; -1 otherwise
}

func (e *Error) Error() string {
	s := fmt.Sprintf("kv: http %d", e.Status)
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

// Is makes errors.Is(err, ErrNotFound), ErrVersionMismatch and ErrTooOld work.
func (e *Error) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.Status == http.StatusNotFound && e.Code == "not_found"
	case ErrVersionMismatch:
		return e.Status == http.StatusPreconditionFailed
	case ErrTooOld:
		return e.Status == http.StatusGone
	}
	return false
}

// Entry is one stored value.
type Entry struct {
	Key         string
	Value       []byte
	Version     uint64
	ExpiresAt   time.Time // zero: never expires
	ContentType string
}

// Text returns the value as a string.
func (e *Entry) Text() string { return string(e.Value) }

// JSON decodes the value into v.
func (e *Entry) JSON(v any) error {
	if err := json.Unmarshal(e.Value, v); err != nil {
		return fmt.Errorf("kv: the value of %q is not valid JSON (content type %q): %w", e.Key, e.ContentType, err)
	}
	return nil
}

// Get reads a key. A missing or expired key is an error that matches ErrNotFound.
func (c *Client) Get(ctx context.Context, key string) (*Entry, error) {
	r, err := c.do(ctx, call{method: http.MethodGet, path: keyPath("/keys/", key), retry: retryAlways})
	if err != nil {
		return nil, err
	}
	e := &Entry{Key: key, Value: r.body, ContentType: r.header.Get("Content-Type")}
	e.Version, _ = strconv.ParseUint(r.header.Get("Kild-Version"), 10, 64)
	if e.Version == 0 {
		e.Version, _ = strconv.ParseUint(strings.Trim(r.header.Get("ETag"), `W/"`), 10, 64)
	}
	if ms, err := strconv.ParseInt(r.header.Get("Kild-Expires-At"), 10, 64); err == nil && ms > 0 {
		e.ExpiresAt = time.UnixMilli(ms)
	}
	return e, nil
}

// GetJSON reads a key and decodes its value into v.
func (c *Client) GetJSON(ctx context.Context, key string, v any) (*Entry, error) {
	e, err := c.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return e, e.JSON(v)
}

// PutOptions tune Put. Zero values leave the defaults.
type PutOptions struct {
	// TTL makes the key expire; rounded up to whole seconds. 0: the store's default TTL, else never.
	TTL time.Duration
	// IfVersion writes only if the key is at this version (compare-and-set).
	IfVersion uint64
	// IfAbsent writes only if the key does not exist.
	IfAbsent bool
	// KeepTTL keeps the key's current expiry.
	KeepTTL bool
	// ContentType overrides the default: application/json for JSON values, text/plain for strings,
	// application/octet-stream for bytes.
	ContentType string
}

// WriteResult is the answer of Put and Expire.
type WriteResult struct {
	Version   uint64
	ExpiresAt time.Time // zero: never expires
}

type wireWrite struct {
	Version   uint64 `json:"version"`
	ExpiresAt int64  `json:"expiresAt"`
}

func (w wireWrite) result() WriteResult {
	r := WriteResult{Version: w.Version}
	if w.ExpiresAt > 0 {
		r.ExpiresAt = time.UnixMilli(w.ExpiresAt)
	}
	return r
}

// encodeValue turns a Go value into raw bytes plus its default content type.
func encodeValue(v any) ([]byte, string, error) {
	switch v := v.(type) {
	case []byte:
		return v, "application/octet-stream", nil
	case string:
		return []byte(v), "text/plain; charset=utf-8", nil
	case json.RawMessage:
		return v, "application/json", nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, "", fmt.Errorf("kv: the value cannot be encoded as JSON: %w; pass []byte or string to store it as is", err)
		}
		return b, "application/json", nil
	}
}

func ttlSeconds(d time.Duration) (int64, error) {
	if d < 0 {
		return 0, fmt.Errorf("kv: the ttl %s is negative; pass a positive duration, or 0 for the store's default", d)
	}
	return int64((d + time.Second - 1) / time.Second), nil
}

// Put stores a value. value is []byte, string, json.RawMessage or any JSON-encodable value. When IfVersion or
// IfAbsent does not hold the error matches ErrVersionMismatch and carries CurrentVersion.
func (c *Client) Put(ctx context.Context, key string, value any, o PutOptions) (WriteResult, error) {
	raw, ct, err := encodeValue(value)
	if err != nil {
		return WriteResult{}, err
	}
	if o.ContentType != "" {
		ct = o.ContentType
	}
	if o.IfAbsent && o.IfVersion != 0 {
		return WriteResult{}, errors.New("kv: IfVersion and IfAbsent cannot be combined; IfAbsent means the key must not exist")
	}
	ttl, err := ttlSeconds(o.TTL)
	if err != nil {
		return WriteResult{}, err
	}
	h := http.Header{"Content-Type": {ct}}
	retry := retryAlways
	if o.IfVersion != 0 {
		h.Set("If-Match", fmt.Sprintf(`"%d"`, o.IfVersion))
		retry = retryUnsent
	}
	if o.IfAbsent {
		h.Set("If-None-Match", "*")
		retry = retryUnsent
	}
	if o.KeepTTL {
		h.Set("Kild-Keep-Ttl", "1")
	}
	q := url.Values{}
	if ttl > 0 {
		q.Set("ttl", strconv.FormatInt(ttl, 10))
	}
	var out wireWrite
	_, err = c.do(ctx, call{method: http.MethodPut, path: keyPath("/keys/", key), query: q, header: h, body: raw, retry: retry, out: &out})
	return out.result(), err
}

// DeleteOptions tune Delete.
type DeleteOptions struct {
	IfVersion uint64 // delete only if the key is at this version
}

// Delete removes a key and reports whether it was there.
func (c *Client) Delete(ctx context.Context, key string, o DeleteOptions) (bool, error) {
	h := http.Header{}
	retry := retryAlways
	if o.IfVersion != 0 {
		h.Set("If-Match", fmt.Sprintf(`"%d"`, o.IfVersion))
		retry = retryUnsent
	}
	var out struct {
		Deleted bool `json:"deleted"`
	}
	_, err := c.do(ctx, call{method: http.MethodDelete, path: keyPath("/keys/", key), header: h, retry: retry, out: &out})
	return out.Deleted, err
}

// ListOptions tune List and Keys.
type ListOptions struct {
	Prefix string
	Cursor string // from the previous page
	Limit  int    // 1..1000, default 100
	Values bool   // include each value
}

// KeyInfo is one listed key.
type KeyInfo struct {
	Key         string
	Version     uint64
	ExpiresAt   time.Time // zero: never expires
	Size        int64
	ContentType string
	Value       []byte // only with ListOptions.Values
}

// ListPage is one page of keys. Cursor is empty on the last page.
type ListPage struct {
	Keys   []KeyInfo
	Cursor string
}

// wireValue is how JSON answers carry a value: JSON content as "value", text as "text", the rest as "data".
type wireValue struct {
	Value json.RawMessage `json:"value"`
	Text  *string         `json:"text"`
	Data  *string         `json:"data"`
}

func (w wireValue) bytes(key string) ([]byte, error) {
	switch {
	case w.Text != nil:
		return []byte(*w.Text), nil
	case w.Data != nil:
		b, err := base64.StdEncoding.DecodeString(*w.Data)
		if err != nil {
			return nil, fmt.Errorf("kv: the value of %q is not valid base64: %w; this is a server bug, report it", key, err)
		}
		return b, nil
	case w.Value != nil:
		return []byte(w.Value), nil
	}
	return nil, nil
}

// List returns one page of keys in the namespace, ordered by key bytes on stores with ordered lists.
func (c *Client) List(ctx context.Context, o ListOptions) (ListPage, error) {
	q := url.Values{}
	if o.Prefix != "" {
		q.Set("prefix", o.Prefix)
	}
	if o.Cursor != "" {
		q.Set("cursor", o.Cursor)
	}
	if o.Limit > 0 {
		q.Set("limit", strconv.Itoa(o.Limit))
	}
	if o.Values {
		q.Set("values", "1")
	}
	var out struct {
		Keys []struct {
			Key         string `json:"key"`
			Version     uint64 `json:"version"`
			ExpiresAt   int64  `json:"expiresAt"`
			Size        int64  `json:"size"`
			ContentType string `json:"contentType"`
			wireValue
		} `json:"keys"`
		Cursor string `json:"cursor"`
	}
	if _, err := c.do(ctx, call{method: http.MethodGet, path: "/keys", query: q, retry: retryAlways, out: &out}); err != nil {
		return ListPage{}, err
	}
	p := ListPage{Keys: make([]KeyInfo, len(out.Keys)), Cursor: out.Cursor}
	for i, k := range out.Keys {
		v, err := k.bytes(k.Key)
		if err != nil {
			return ListPage{}, err
		}
		p.Keys[i] = KeyInfo{Key: k.Key, Version: k.Version, Size: k.Size, ContentType: k.ContentType, Value: v}
		if k.ExpiresAt > 0 {
			p.Keys[i].ExpiresAt = time.UnixMilli(k.ExpiresAt)
		}
	}
	return p, nil
}

// Keys iterates over every key that matches, following cursors page by page. It stops at the first error,
// which it yields.
//
//	for k, err := range c.Keys(ctx, kv.ListOptions{Prefix: "user/"}) { ... }
func (c *Client) Keys(ctx context.Context, o ListOptions) iter.Seq2[KeyInfo, error] {
	return func(yield func(KeyInfo, error) bool) {
		for {
			p, err := c.List(ctx, o)
			if err != nil {
				yield(KeyInfo{}, err)
				return
			}
			for _, k := range p.Keys {
				if !yield(k, nil) {
					return
				}
			}
			if p.Cursor == "" {
				return
			}
			if p.Cursor == o.Cursor {
				yield(KeyInfo{}, fmt.Errorf("kv: the server returned the same cursor %q twice; stopping so the listing does not loop forever, this is a server bug, report it", p.Cursor))
				return
			}
			o.Cursor = p.Cursor
		}
	}
}

type wireEntry struct {
	Key         string `json:"key"`
	Found       bool   `json:"found"`
	Version     uint64 `json:"version"`
	ExpiresAt   int64  `json:"expiresAt"`
	ContentType string `json:"contentType"`
	wireValue
}

// BulkGet reads up to 100 keys in one request. The result is in the order of keys, nil for a missing key.
func (c *Client) BulkGet(ctx context.Context, keys ...string) ([]*Entry, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	var out struct {
		Entries []wireEntry `json:"entries"`
	}
	if _, err := c.doJSON(ctx, "/bulk/get", map[string]any{"keys": keys}, retryAlways, &out); err != nil {
		return nil, err
	}
	res := make([]*Entry, len(out.Entries))
	for i, w := range out.Entries {
		if !w.Found {
			continue
		}
		v, err := w.bytes(w.Key)
		if err != nil {
			return nil, err
		}
		res[i] = &Entry{Key: w.Key, Value: v, Version: w.Version, ContentType: w.ContentType}
		if w.ExpiresAt > 0 {
			res[i].ExpiresAt = time.UnixMilli(w.ExpiresAt)
		}
	}
	return res, nil
}

// Op is one operation of Bulk; build it with PutOp or DeleteOp.
type Op struct {
	put   bool
	key   string
	value any
	o     PutOptions
}

// PutOp is a put inside Bulk. KeepTTL is not available in a bulk.
func PutOp(key string, value any, o PutOptions) Op {
	return Op{put: true, key: key, value: value, o: o}
}

// DeleteOp is a delete inside Bulk; ifVersion 0 deletes unconditionally.
func DeleteOp(key string, ifVersion uint64) Op {
	return Op{key: key, o: PutOptions{IfVersion: ifVersion}}
}

// Bulk applies up to 100 puts and deletes atomically: all or none. It returns one version per op (a delete
// gives the store version). A failed condition is an error matching ErrVersionMismatch whose Index names the
// op. Bulk is retried only when the server cannot have applied it (429, or the request was never sent).
func (c *Client) Bulk(ctx context.Context, ops ...Op) ([]uint64, error) {
	if len(ops) == 0 {
		return nil, nil
	}
	wire := make([]map[string]any, len(ops))
	for i, op := range ops {
		m := map[string]any{"key": op.key}
		if op.o.IfVersion != 0 {
			m["ifVersion"] = op.o.IfVersion
		}
		if !op.put {
			m["op"] = "delete"
			wire[i] = m
			continue
		}
		m["op"] = "put"
		if op.o.KeepTTL {
			return nil, fmt.Errorf("kv: bulk op %d (%q): KeepTTL is not available in a bulk; use Put for that key", i, op.key)
		}
		if op.o.IfAbsent && op.o.IfVersion != 0 {
			return nil, fmt.Errorf("kv: bulk op %d (%q): IfVersion and IfAbsent cannot be combined", i, op.key)
		}
		switch v := op.value.(type) {
		case []byte:
			m["data"], m["contentType"] = base64.StdEncoding.EncodeToString(v), "application/octet-stream"
		case string:
			m["text"], m["contentType"] = v, "text/plain; charset=utf-8"
		default:
			raw, _, err := encodeValue(v)
			if err != nil {
				return nil, fmt.Errorf("kv: bulk op %d (%q): %w", i, op.key, err)
			}
			m["value"], m["contentType"] = json.RawMessage(raw), "application/json"
		}
		if op.o.ContentType != "" {
			m["contentType"] = op.o.ContentType
		}
		ttl, err := ttlSeconds(op.o.TTL)
		if err != nil {
			return nil, fmt.Errorf("kv: bulk op %d (%q): %w", i, op.key, err)
		}
		if ttl > 0 {
			m["ttl"] = ttl
		}
		if op.o.IfAbsent {
			m["ifAbsent"] = true
		}
		wire[i] = m
	}
	var out struct {
		Versions []uint64 `json:"versions"`
	}
	if _, err := c.doJSON(ctx, "/bulk", map[string]any{"ops": wire}, retryUnsent, &out); err != nil {
		return nil, err
	}
	return out.Versions, nil
}

// IncrOptions tune Incr.
type IncrOptions struct {
	TTL time.Duration // set the key's expiry with the increment; 0 leaves it as it is
}

// IncrResult is the answer of Incr.
type IncrResult struct {
	Value   int64
	Version uint64
}

// Incr adds delta (which may be negative) to a decimal integer value; a missing key starts at 0. A value that
// is not a number is a 409 not_a_number, going past int64 a 409 overflow. Incr is retried only when the server
// cannot have applied it (429, or the request was never sent), so a lost answer is never counted twice.
func (c *Client) Incr(ctx context.Context, key string, delta int64, o IncrOptions) (IncrResult, error) {
	req := map[string]any{"delta": delta}
	ttl, err := ttlSeconds(o.TTL)
	if err != nil {
		return IncrResult{}, err
	}
	if ttl > 0 {
		req["ttl"] = ttl
	}
	var out struct {
		Value   int64  `json:"value"`
		Version uint64 `json:"version"`
	}
	_, err = c.doJSON(ctx, keyPath("/incr/", key), req, retryUnsent, &out)
	return IncrResult{Value: out.Value, Version: out.Version}, err
}

// Expire sets a key's expiry from now (rounded up to whole seconds); 0 removes it. A missing key matches
// ErrNotFound.
func (c *Client) Expire(ctx context.Context, key string, ttl time.Duration) (WriteResult, error) {
	s, err := ttlSeconds(ttl)
	if err != nil {
		return WriteResult{}, err
	}
	var out wireWrite
	_, err = c.doJSON(ctx, keyPath("/expire/", key), map[string]any{"ttl": s}, retryAlways, &out)
	return out.result(), err
}

// Stats are the store's counters.
type Stats struct {
	Keys      int64  `json:"keys"`
	SizeBytes int64  `json:"sizeBytes"`
	Version   uint64 `json:"version"`
}

// Stats returns the store's counters. Version is the store's write counter: read it before a full listing and
// Watch from it to miss nothing.
func (c *Client) Stats(ctx context.Context) (Stats, error) {
	var s Stats
	_, err := c.do(ctx, call{method: http.MethodGet, retry: retryAlways, out: &s})
	return s, err
}

// keyPath percent-encodes each segment of a key and keeps "/" literal.
func keyPath(prefix, key string) string {
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return prefix + strings.Join(segs, "/")
}

type retryPolicy int

const (
	// retryAlways: 429, 503 and any network error. For reads and writes that give the same result twice.
	retryAlways retryPolicy = iota
	// retryUnsent: 429 and errors before the request left. For writes a second copy would change (incr,
	// bulk, conditional writes): the server may have applied the first one even if its answer was lost.
	retryUnsent
)

type call struct {
	method, path string
	query        url.Values
	header       http.Header
	body         []byte
	retry        retryPolicy
	out          any
}

type answer struct {
	header http.Header
	body   []byte
}

func (c *Client) doJSON(ctx context.Context, path string, v any, retry retryPolicy, out any) (answer, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return answer{}, fmt.Errorf("kv: cannot encode the request: %w", err)
	}
	return c.do(ctx, call{method: http.MethodPost, path: path, header: http.Header{"Content-Type": {"application/json"}}, body: b, retry: retry, out: out})
}

// do sends a request, retrying as its policy allows. Non-2xx answers become *Error.
func (c *Client) do(ctx context.Context, cl call) (answer, error) {
	if c.ns != "" {
		if cl.query == nil {
			cl.query = url.Values{}
		}
		cl.query.Set("ns", c.ns)
	}
	for attempt := 0; ; attempt++ {
		a, fail, err := c.once(ctx, cl)
		if err == nil {
			return a, nil
		}
		var e *Error
		isErr := errors.As(err, &e)
		retryable := ctx.Err() == nil && attempt < c.retries && (isErr && e.Status == http.StatusTooManyRequests ||
			fail == failUnsent ||
			cl.retry == retryAlways && (fail == failNetwork || isErr && e.Status == http.StatusServiceUnavailable))
		if !retryable {
			return a, err
		}
		d := backoff(c.backoffBase, c.backoffMax, attempt)
		if isErr && e.RetryAfter > 0 {
			d = e.RetryAfter
		}
		if !sleep(ctx, d) {
			return a, err
		}
	}
}

type failure int

const (
	failFinal   failure = iota // an answer, or a problem retrying cannot fix
	failUnsent                 // the connection failed before the request was written: the server saw nothing
	failNetwork                // the connection failed after the request was written: the server may have acted
)

// once sends one attempt and says what kind of failure it met.
func (c *Client) once(ctx context.Context, cl call) (answer, failure, error) {
	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(i httptrace.WroteRequestInfo) {
		if i.Err == nil {
			wrote.Store(true)
		}
	}})
	u := c.url + cl.path
	if len(cl.query) > 0 {
		u += "?" + cl.query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, cl.method, u, bytes.NewReader(cl.body))
	if err != nil {
		return answer{}, failFinal, fmt.Errorf("kv: bad store url %q: %w; it should look like https://kild.example.com/v1/data/kv/<id>", c.url, err)
	}
	for k, v := range cl.header {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.hc.Do(req)
	if err != nil {
		if !wrote.Load() {
			return answer{}, failUnsent, fmt.Errorf("kv: request to %s failed before it was sent: %w; check that the store url is reachable from here", c.url+cl.path, err)
		}
		return answer{}, failNetwork, fmt.Errorf("kv: request to %s failed: %w", c.url+cl.path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResponse+1))
	if err != nil {
		return answer{}, failNetwork, fmt.Errorf("kv: reading the answer from %s failed: %w", c.url+cl.path, err)
	}
	if int64(len(raw)) > c.maxResponse {
		return answer{}, failFinal, fmt.Errorf("kv: the answer from %s is larger than %d bytes; raise it with kv.WithMaxResponse", c.url+cl.path, c.maxResponse)
	}
	a := answer{header: resp.Header, body: raw}
	if resp.StatusCode/100 != 2 {
		return a, failFinal, parseError(resp, raw)
	}
	if cl.out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, cl.out); err != nil {
			return a, failFinal, fmt.Errorf("kv: the answer from %s is not the expected JSON: %w; check that the url points at a Kild key-value store", c.url+cl.path, err)
		}
	}
	return a, failFinal, nil
}

func parseError(resp *http.Response, raw []byte) *Error {
	e := &Error{Status: resp.StatusCode, Index: -1}
	var p struct {
		Code           string `json:"code"`
		Title          string `json:"title"`
		Detail         string `json:"detail"`
		CurrentVersion uint64 `json:"currentVersion"`
		Index          *int   `json:"index"`
	}
	if json.Unmarshal(raw, &p) == nil {
		e.Code, e.Title, e.Detail, e.CurrentVersion = p.Code, p.Title, p.Detail, p.CurrentVersion
		if p.Index != nil {
			e.Index = *p.Index
		}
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

// backoff is exponential with jitter: half to full of min(max, base*2^failures).
func backoff(base, maxDelay time.Duration, failures int) time.Duration {
	d := base
	for i := 0; i < failures && d < maxDelay; i++ {
		d *= 2
	}
	d = min(d, maxDelay)
	if d <= 0 {
		return 0
	}
	return d/2 + time.Duration(rand.Int63n(int64(d/2)+1))
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
