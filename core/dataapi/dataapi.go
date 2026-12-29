// Package dataapi is the data API (D207, D252): the mount /v1/data/ through
// which applications reach their queue (and, from wave 4, key-value)
// resources with a resource token, never a user's credentials.
//
// A resource token names one resource, the verbs it may use and the
// resource's token generation, and is signed with HMAC-SHA256 under its
// environment's key:
//
//	kdt_ base64url("v1|<key id>|<resource id>|<generation>|<verb,verb>") "." base64url(mac)
//
// It is checked against memory only: the payload names the resource, the
// in-memory view of head revisions (Options.Lookup) gives its environment,
// kind and current generation, and the environment's key is cached after its
// first use (Options.Keys). So a request never reads the system database
// once warm, a token for one resource never reaches another (403), and
// bumping the resource's generation revokes every token it has (401). Every
// token gets a token bucket (dataapi.rate per second; over it, 429 with
// Retry-After, which is the back-pressure) and every body a limit
// (dataapi.body.max_bytes; over it, 413).
//
// A feature registers its routes once, before the server starts:
//
//	d.Handle("queues", "POST", "messages", dataapi.VerbPublish, h)   // POST /v1/data/queues/{id}/messages
//
// and h gets the request and the resource the token was checked against. The
// kv package (wave 4) registers its routes the same way.
//
// A function has a token of its own (D358, function.go): it names the function
// and when it ends, and what it opens is read from the canvas at each request.
package dataapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

// Prefix is the mount.
const Prefix = "/v1/data/"

// Verbs a token may carry.
const (
	VerbPublish = "publish" // queues: send messages
	VerbConsume = "consume" // queues: pull, ack, nack, extend
	VerbRead    = "read"    // key-value: get, list, watch
	VerbWrite   = "write"   // key-value: put, delete

	VerbWorkflowStart = "workflow.start" // workflows (D380): start one
	VerbWorkflowEvent = "workflow.event" // workflows: send an event
)

// Verbs lists every verb, for validation.
var Verbs = []string{VerbPublish, VerbConsume, VerbRead, VerbWrite, VerbWorkflowStart, VerbWorkflowEvent}

var group = config.GroupOf("Data API")

// Settings.
var (
	SetRate = config.NewInt("dataapi.rate", 500, config.UnitOf("/s"), config.Range(1, 1_000_000), group, config.In(config.ScopeInstance, config.ScopeProject),
		config.Desc("Data API rate per token", "Requests per second one resource token may make; bursts up to the same number. Past it the answer is 429 with Retry-After, which clients treat as back-pressure."))
	SetBodyMax = config.NewInt("dataapi.body.max_bytes", 1<<20, config.UnitOf("bytes"), config.Range(1024, 64<<20), group, config.In(config.ScopeInstance, config.ScopeProject),
		config.Desc("Data API request size", "Largest request body the data API reads (a batch of messages, a value). Larger ones get 413."))
	SetPublicURL = config.NewString("dataapi.public_url", "", group, config.In(config.ScopeInstance, config.ScopeProject),
		config.Desc("Data API address", "The base URL services use to reach the data API, written into a queue's QUEUE_URL. Empty: server.public_url. "+
			"Containers cannot reach localhost: when Kild's public URL is http://localhost:…, set this to an address they can reach (the host's LAN or bridge address, or Kild's private name)."))
	SetBuckets = config.NewInt("dataapi.rate.tokens_max", 100_000, config.Range(100, 10_000_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Rate limiter memory", "Most tokens the rate limiter tracks at once; past it, buckets idle for a minute are dropped."))
)

// Resource is what a token is checked against: one entry of an environment's head revision.
type Resource struct {
	ID, Env, Project string
	Kind             domain.ResourceKind
	Name             string
	Generation       int64
	Spec             json.RawMessage
}

// Key is one environment signing key.
type Key struct {
	ID     string
	Secret []byte
}

// Options wire the server to the core.
type Options struct {
	Config *config.Resolver
	// Lookup returns a resource of a head revision from memory (a miss may
	// load it once); ErrUnknown when there is no such resource.
	Lookup func(ctx context.Context, id string) (Resource, error)
	// Keys returns an environment's signing keys, the current one first.
	Keys func(ctx context.Context, env string) ([]Key, error)
	// Grant returns the resource that function fn is connected to and that a
	// path calls ref (its id, or its name), with what fn may do there. ErrNoEdge
	// when nothing on the canvas connects them, ErrNoTokens when fn may have no
	// token at all. nil: functions have no tokens.
	Grant func(ctx context.Context, fn Resource, ref string) (Resource, []string, error)
	// Recheck is how often a function's request that stays open is checked
	// again; nil: a second.
	Recheck func() time.Duration
	Log     *slog.Logger
	Now     func() time.Time // tests; nil: time.Now
}

// ErrUnknown is Lookup's answer for a resource that does not exist.
var ErrUnknown = errors.New("no such resource")

// Handler serves one data route for the resource the token was checked against.
type Handler func(w http.ResponseWriter, r *http.Request, res Resource)

// Server is the /v1/data/ mount.
type Server struct {
	o   Options
	mux *http.ServeMux

	bodyMax map[string]func(config.Chain) int64 // route kinds with their own limit

	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

// New makes a Server; register routes with Handle, then serve it at Prefix.
func New(o Options) *Server {
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	s := &Server{o: o, mux: http.NewServeMux(), bodyMax: map[string]func(config.Chain) int64{}, buckets: map[string]*bucket{}}
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		Problem(w, http.StatusNotFound, "not_found", "No such data endpoint", fmt.Sprintf("%s %s is not part of the data API. Queues: POST /v1/data/queues/{id}/messages, /pull, /ack, /nack, /extend. Key-value: GET, PUT and DELETE /v1/data/kv/{id}/keys/{key}, GET /v1/data/kv/{id}/keys, POST /v1/data/kv/{id}/bulk. Buckets: GET, PUT and DELETE /v1/data/buckets/{id}/objects/{key}, GET /v1/data/buckets/{id}/objects. Databases: POST /v1/data/sql/{id}, POST /v1/data/sql/{id}/batch. Workflows: POST /v1/data/workflows/{id}/runs, POST /v1/data/workflows/{id}/events.", r.Method, r.URL.Path))
	})
	return s
}

func (s *Server) now() time.Time {
	if s.o.Now != nil {
		return s.o.Now()
	}
	return time.Now()
}

// Handle registers method Prefix<kind>/{id}/<path> for tokens carrying verb.
func (s *Server) Handle(kind, method, path, verb string, h Handler) {
	if !slices.Contains(Verbs, verb) {
		panic("dataapi: unknown verb " + verb)
	}
	pattern := method + " " + Prefix + kind + "/{id}"
	if path != "" {
		pattern += "/" + path
	}
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, kind, verb, h) })
}

// BodyMax gives the routes of kind a body limit of their own in place of
// dataapi.body.max_bytes. Call it before the server starts.
func (s *Server) BodyMax(kind string, limit func(config.Chain) int64) { s.bodyMax[kind] = limit }

// ServeHTTP serves every registered route. A path that is not clean is
// refused, not redirected: the mux would answer 301 to the cleaned path,
// and a client following it with a PUT writes an empty value to another key.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p := r.URL.EscapedPath(); p != path.Clean(p) && p != path.Clean(p)+"/" {
		Problem(w, http.StatusBadRequest, "invalid_path", "Not a clean path",
			fmt.Sprintf("%s has an empty segment (//) or a . or .. segment, which servers and proxies rewrite to another address. A key or an object's name may not contain them here: rename it (for example replace // with /).", p))
		return
	}
	s.mux.ServeHTTP(w, r)
}

// Problem writes an RFC 9457 problem document, the same shape as the rest of the API.
func Problem(w http.ResponseWriter, status int, code, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "code": code, "title": title, "detail": detail}) // the client may have left
}

// Kinds maps a route kind to its resource kind.
// The databases of "sql" are services, which its handler tells apart.
var Kinds = map[string]domain.ResourceKind{"queues": domain.KindQueue, "kv": domain.KindKV, "buckets": domain.KindBucket}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, kind, verb string, h Handler) {
	tok, ok := bearer(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="kild-data"`)
		Problem(w, http.StatusUnauthorized, "token_missing", "No resource token",
			"Send the resource's token as Authorization: Bearer kdt_…. In a function that is KILD_TOKEN (kild.token in wasi:config). Elsewhere, connect the service to the resource on the canvas and Kild sets it in a variable (for a queue named orders: ORDERS_QUEUE_TOKEN; for a key-value store named sessions: SESSIONS_KV_TOKEN).")
		return
	}
	t, err := Parse(tok)
	if err != nil {
		Problem(w, http.StatusUnauthorized, "token_invalid", "Not a resource token", err.Error()+". Use the value of the token variable Kild set when the service was connected to the resource.")
		return
	}
	res, err := s.o.Lookup(r.Context(), t.Resource)
	if err != nil {
		if errors.Is(err, ErrUnknown) {
			Problem(w, http.StatusUnauthorized, "token_unknown_resource", "Token for a resource that is gone",
				"The resource this token was made for no longer exists. Connect the service to the resource it should use and redeploy it.")
			return
		}
		s.o.Log.Warn("data API lookup", "resource", t.Resource, "err", err)
		Problem(w, http.StatusServiceUnavailable, "unavailable", "Could not check the token", "Kild could not read the resource's settings just now. Retry in a moment.")
		return
	}
	keys, err := s.o.Keys(r.Context(), res.Env)
	if err != nil {
		s.o.Log.Warn("data API keys", "env", res.Env, "err", err)
		Problem(w, http.StatusServiceUnavailable, "unavailable", "Could not check the token", "Kild could not read the environment's signing key just now. Retry in a moment.")
		return
	}
	if !t.Verify(keys) {
		Problem(w, http.StatusUnauthorized, "token_invalid", "Token signature does not match",
			"This token was not made by this Kild for this environment (copied from another instance, or edited). Connect the service to the resource again and redeploy it.")
		return
	}
	if t.Function {
		s.serveFunction(w, r, t, res, kind, verb, h)
		return
	}
	if t.Generation != res.Generation {
		Problem(w, http.StatusUnauthorized, "token_revoked", "Token revoked",
			fmt.Sprintf("The tokens of %s were rotated (generation %d, this token has %d). Redeploy the services connected to it so they get the new token.", res.Name, res.Generation, t.Generation))
		return
	}
	if id := r.PathValue("id"); id != t.Resource {
		Problem(w, http.StatusForbidden, "token_other_resource", "Token for another resource",
			fmt.Sprintf("This token belongs to %s (%s), not to %s. Use the token variable of the resource you call, or connect the service to it on the canvas.", res.Name, t.Resource, id))
		return
	}
	if kind == "sql" { // these tokens are for one queue, store or bucket
		Problem(w, http.StatusForbidden, "token_verb", "Only for functions", "SQL over HTTP takes a function's own token (KILD_TOKEN), not a resource token.")
		return
	}
	if want := Kinds[kind]; want != "" && res.Kind != want {
		wrongKind(res, want).write(w)
		return
	}
	if !slices.Contains(t.Verbs, verb) {
		Problem(w, http.StatusForbidden, "token_verb", "The token may not do this",
			fmt.Sprintf("This token may %s, not %s. Use the resource's full token (QUEUE_TOKEN of a queue, KV_TOKEN of a key-value store; QUEUE_PUBLISH_TOKEN may only publish, KV_READ_TOKEN only read).", strings.Join(t.Verbs, " and "), verb))
		return
	}
	if s.admit(w, r, t.bucketKey(), kind, res) {
		h(w, r, res)
	}
}

func wrongKind(res Resource, want domain.ResourceKind) *Refusal {
	return &Refusal{http.StatusNotFound, "not_found", "No such endpoint for this resource", fmt.Sprintf("%s is a %s, not a %s.", res.Name, res.Kind, want)}
}

// admit spends one request of the token's rate and limits the body; false:
// it answered 429.
func (s *Server) admit(w http.ResponseWriter, r *http.Request, bucket, kind string, res Resource) bool {
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: res.Project}}
	if wait := s.take(bucket, float64(SetRate.Get(s.o.Config, chain))); wait > 0 {
		secs := int(math.Ceil(wait.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
		Problem(w, http.StatusTooManyRequests, "rate_limited", "Too many requests",
			fmt.Sprintf("This token passed dataapi.rate (%d requests a second). Slow down and retry after %d s, batch messages, or raise dataapi.rate for the project.", SetRate.Get(s.o.Config, chain), max(secs, 1)))
		return false
	}
	if r.Body != nil {
		limit := int64(SetBodyMax.Get(s.o.Config, chain))
		if own := s.bodyMax[kind]; own != nil {
			limit = own(chain)
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	return true
}

func bearer(r *http.Request) (string, bool) {
	a := r.Header.Get("Authorization")
	if len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
		return strings.TrimSpace(a[7:]), true
	}
	return "", false
}

// take spends one token of a bucket and returns how long until one is there
// when it is empty (0: allowed).
func (s *Server) take(key string, rate float64) time.Duration {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.buckets[key]
	if b == nil {
		if len(s.buckets) >= SetBuckets.Get(s.o.Config, config.Instance) {
			for k, x := range s.buckets {
				if now.Sub(x.last) > time.Minute {
					delete(s.buckets, k)
				}
			}
		}
		b = &bucket{tokens: rate, last: now}
		s.buckets[key] = b
	}
	b.tokens = min(rate, b.tokens+now.Sub(b.last).Seconds()*rate)
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return 0
	}
	return time.Duration((1 - b.tokens) / rate * float64(time.Second))
}

// MaxBodyError reports a body over dataapi.body.max_bytes, for handlers.
func MaxBodyError(err error) bool {
	var mb *http.MaxBytesError
	return errors.As(err, &mb)
}

// ---- tokens ----

// Token is a parsed resource token, or a function's (Function).
type Token struct {
	KeyID      string
	Resource   string // the function's id in a function's token
	Generation int64
	Verbs      []string
	Function   bool
	Expires    time.Time // a function's token only
	payload    string
	mac        []byte
}

const tokenPrefix = "kdt_"

// InText finds the tokens in a text. A signature has a fixed length, so what follows a token in a file is no part of it.
var InText = regexp.MustCompile(tokenPrefix + `[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{43}`)

func sign(k Key, payload string) []byte {
	m := hmac.New(sha256.New, k.Secret)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// Mint makes a token for resource at generation that may use verbs.
func Mint(k Key, resource string, generation int64, verbs []string) string {
	vs := slices.Clone(verbs)
	slices.Sort(vs)
	return seal(k, strings.Join([]string{"v1", k.ID, resource, strconv.FormatInt(generation, 10), strings.Join(vs, ",")}, "|"))
}

func seal(k Key, payload string) string {
	return tokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(sign(k, payload))
}

// Parse reads a token without checking its signature (Verify does).
func Parse(s string) (Token, error) {
	body, ok := strings.CutPrefix(s, tokenPrefix)
	if !ok {
		return Token{}, errors.New("a resource token starts with kdt_")
	}
	p, m, ok := strings.Cut(body, ".")
	if !ok {
		return Token{}, errors.New("the token is cut short")
	}
	raw, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return Token{}, errors.New("the token is damaged")
	}
	mac, err := base64.RawURLEncoding.DecodeString(m)
	if err != nil || len(mac) != sha256.Size {
		return Token{}, errors.New("the token's signature is damaged")
	}
	f := strings.Split(string(raw), "|")
	if len(f) == 4 && f[0] == "v2" {
		until, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil || f[2] == "" {
			return Token{}, errors.New("the token is damaged")
		}
		return Token{KeyID: f[1], Resource: f[2], Function: true, Expires: time.Unix(until, 0), payload: string(raw), mac: mac}, nil
	}
	if len(f) != 5 || f[0] != "v1" {
		return Token{}, errors.New("the token is from an unknown version")
	}
	gen, err := strconv.ParseInt(f[3], 10, 64)
	if err != nil || f[2] == "" {
		return Token{}, errors.New("the token is damaged")
	}
	var verbs []string
	if f[4] != "" {
		verbs = strings.Split(f[4], ",")
	}
	return Token{KeyID: f[1], Resource: f[2], Generation: gen, Verbs: verbs, payload: string(raw), mac: mac}, nil
}

// Verify checks the signature with the key the token names (constant-time compare).
func (t Token) Verify(keys []Key) bool {
	for _, k := range keys {
		if k.ID == t.KeyID && len(k.Secret) > 0 {
			return hmac.Equal(sign(k, t.payload), t.mac)
		}
	}
	return false
}

func (t Token) bucketKey() string {
	return t.Resource + "/" + base64.RawURLEncoding.EncodeToString(t.mac[:12])
}

// Allow spends one request of a key's dataapi.rate bucket, for the fronts
// that carry the data API's traffic over another protocol (core/compat): how
// long until there is one when it is empty (0: allowed), and the rate.
func (s *Server) Allow(key, project string) (wait time.Duration, rate int) {
	rate = SetRate.Get(s.o.Config, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: project}})
	return s.take(key, float64(rate)), rate
}
