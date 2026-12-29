package api

// The addresses Sentry's SDKs send errors to: /api/{number}/envelope/ and the older /api/{number}/store/ (D384).
//
// They are open to the whole internet, so they stand before everything else this server does: no cookie, no token, no
// session and no idempotency key plays a part, and nothing here reaches another part of Kild. What is cheap to check
// comes first, and memory and processor time are only spent on requests that brought the right key:
//
//	how many this address sent → the page → the key → how many the service got → how many are read right now →
//	the body, up to a limit → unpacking, up to a limit, a few at a time → the queue
//
// Who shows the key only in the envelope has no more than its first line read before it, in places of their own. So
// whoever has none takes nothing from those who have one.
//
// What is refused is counted and never logged one by one: a flood must not fill the log either (GlitchTip's issue
// 497). Pages of other sites may send here, and only here: the answer has no credentials and shows nothing.
//
// Sources: Sentry's developer documentation (envelopes, authentication, rate limits), MDN on CORS.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"net/netip"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/issues"
	"github.com/lu2000luk/kild/core/issues/envelope"
	"github.com/lu2000luk/kild/core/tcphttp"
)

var reIssueIngest = regexp.MustCompile(`^/api/([^/]+)/(envelope|store)/?$`)

// issueGate is what the addresses remember between requests, all of it bounded.
type issueGate struct {
	mu        sync.Mutex
	open      map[string]int      // requests being read, by who counts them (places)
	seen      map[string]struct{} // events of late: SDKs send again when an answer got lost
	ring      []string
	at        int
	count     map[string]*IssueKeyCounts // by service that has a key
	told      map[string]bool            // what is about to be told
	tell      func(service string)       // its counts changed; at most once a second
	addresses *issues.Buckets
	services  *issues.Buckets
	parse     chan struct{}     // how many are unpacked at the same time
	turns     [64]chan struct{} // and one of each service, which share these by their id
}

const issueSeenMax = 10_000

func newIssueGate() *issueGate {
	g := &issueGate{open: map[string]int{}, seen: map[string]struct{}{}, ring: make([]string, issueSeenMax), count: map[string]*IssueKeyCounts{}, told: map[string]bool{}, tell: func(string) {},
		addresses: issues.NewBuckets(1), services: issues.NewBuckets(math.MaxInt), parse: make(chan struct{}, max(runtime.NumCPU()/4, 1))}
	for i := range g.turns {
		g.turns[i] = make(chan struct{}, 1)
	}
	return g
}

// turn waits until a body of this service may be unpacked, and gives what ends that; nil: it took too long.
func (g *issueGate) turn(ctx context.Context, service string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(service)) // never fails
	own := g.turns[h.Sum32()%uint32(len(g.turns))]
	late := time.NewTimer(5 * time.Second)
	defer late.Stop()
	for i, c := range []chan struct{}{own, g.parse} { // its own first: who waits for that holds up nobody else
		select {
		case c <- struct{}{}:
			continue
		case <-ctx.Done():
		case <-late.C:
		}
		if i > 0 {
			<-own
		}
		return nil
	}
	return func() { <-g.parse; <-own }
}

func (g *issueGate) counts(service string) IssueKeyCounts {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c := g.count[service]; c != nil {
		return *c
	}
	return IssueKeyCounts{}
}

func (g *issueGate) add(service string, f func(c *IssueKeyCounts)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.count[service]
	if c == nil {
		c = &IssueKeyCounts{}
		g.count[service] = c
	}
	f(c)
	g.soon(service, func() { g.tell(service) })
}

// soon runs f in a second, once for whatever asks under the same key until then. The caller holds g.mu.
func (g *issueGate) soon(key string, f func()) {
	if g.told[key] {
		return
	}
	g.told[key] = true
	time.AfterFunc(time.Second, func() {
		g.mu.Lock()
		delete(g.told, key)
		g.mu.Unlock()
		f()
	})
}

// places says who counts a request while it is read, and how many each may have. pool "" is of those with the right key.
func places(pool, service, address string, most int) map[string]int {
	out := map[string]int{pool + " all": max(most, 1), pool + " service " + service: max(most/4, 1)}
	if address != "" { // the private ones have no limit of their own
		out[pool+" address "+address] = max(most/8, 1)
	}
	return out
}

// enter takes a place with each of who, or with none.
func (g *issueGate) enter(who map[string]int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k, most := range who {
		if g.open[k] >= most {
			return false
		}
	}
	for k := range who {
		g.open[k]++
	}
	return true
}

func (g *issueGate) leave(who map[string]int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k := range who {
		if g.open[k]--; g.open[k] <= 0 {
			delete(g.open, k)
		}
	}
}

func (g *issueGate) known(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.seen[id]
	return ok
}

func (g *issueGate) remember(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.seen[id]; ok {
		return
	}
	delete(g.seen, g.ring[g.at])
	g.ring[g.at], g.seen[id] = id, struct{}{}
	g.at = (g.at + 1) % len(g.ring)
}

// issueAddress is who sends, for the limit per visitor: a home has a whole /64 of IPv6. Empty: a private address,
// where the services of this machine and its network are.
func issueAddress(ip string) (netip.Addr, string) {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return a, "?"
	}
	a = a.Unmap().WithZone("")
	switch {
	case a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast():
		return a, ""
	case a.Is6():
		p, _ := a.Prefix(64)
		return a, p.String()
	}
	return a, a.String()
}

// issueIngest answers the addresses of SDKs and passes everything else on.
func (s *Server) issueIngest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		m := reIssueIngest.FindStringSubmatch(r.URL.Path)
		if m == nil {
			next.ServeHTTP(w, r)
			return
		}
		number, _ := strconv.ParseInt(m[1], 10, 64) // what is no number is nobody's: 0
		s.takeIssue(w, r, number, m[2] == "store")
	})
}

// issueOriginMay: pages on the service's list, and Kild's own, which sends the test error.
func (s *Server) issueOriginMay(r *http.Request, k *issueKey, origin string) bool {
	if k.allows(origin) || origin == s.publicURL() {
		return true
	}
	_, host, _ := strings.Cut(origin, "://")
	return host != "" && host == r.Host
}

// issueLimits is Sentry's header that names what to stop sending, and for how many seconds.
func issueLimits(wait time.Duration, categories string) string {
	return strconv.Itoa(int(math.Ceil(wait.Seconds()))) + ":" + categories + ":key"
}

func (s *Server) takeIssue(w http.ResponseWriter, r *http.Request, number int64, bare bool) {
	g := s.issues().gate
	h := w.Header()
	origin := r.Header.Get("Origin")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	h.Set("Vary", "Origin")
	open := func() {
		if origin != "" { // a browser may read whether it has to wait
			h.Set("Access-Control-Allow-Origin", "*")
			h.Set("Access-Control-Expose-Headers", "Retry-After, X-Sentry-Rate-Limits, X-Sentry-Error")
		}
	}
	no := func(status int, code, title, detail string) {
		h.Set("X-Sentry-Error", title)
		writeProblem(w, status, code, title, detail)
	}
	wait := func(d time.Duration, detail string) {
		h.Set("Retry-After", strconv.Itoa(int(math.Ceil(d.Seconds()))))
		h.Set("X-Sentry-Rate-Limits", issueLimits(d, "error;default"))
		no(http.StatusTooManyRequests, "slow_down", "Too many errors", detail)
	}
	if err := s.loadIssueKeys(r.Context()); err != nil {
		no(http.StatusServiceUnavailable, "not_ready", "Not ready", "Kild cannot read its keys right now. Try again in a moment.")
		return
	}
	keys := &s.issues().keys
	keys.mu.RLock()
	k := keys.byNumber[number]
	keys.mu.RUnlock()

	switch r.Method {
	case http.MethodOptions:
		if k == nil || !k.On || !s.issueOriginMay(r, k, origin) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		open()
		h.Set("Access-Control-Allow-Methods", "POST")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Content-Encoding, X-Sentry-Auth, Authorization, Sentry-Trace, Baggage, X-Requested-With")
		h.Set("Access-Control-Max-Age", "86400")
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
	default:
		h.Set("Allow", "POST, OPTIONS")
		no(http.StatusMethodNotAllowed, "post_only", "Only POST", "This address takes errors from Sentry's SDKs, sent with POST.")
		return
	}

	now := time.Now()
	c := s.cfg
	get := func(e interface {
		Get(*config.Resolver, config.Chain) int
	}) int {
		return e.Get(c, config.Instance)
	}
	// Also for whoever is refused: the server reads on for a while after the answer. The next request on the connection has its own.
	_ = http.NewResponseController(w).SetReadDeadline(now.Add(issues.SetSDKReadTimeout.Get(c, config.Instance))) // a connection without one is bounded by the server's own
	from := s.clientIP(r)
	if setTrustForwarded.Get(c, config.Instance) && r.Header.Get("X-Forwarded-For") != "" { // the last one is what the proxy saw; those before it are what the visitor wrote
		from = tcphttp.LastForwarded(r)
	}
	ip, address := issueAddress(from)
	if address != "" {
		g.addresses.Limit(get(issues.SetSDKAddresses))
		if d := g.addresses.Take(address, float64(get(issues.SetSDKAddressRate)), get(issues.SetSDKAddressBurst), 1, now); d > 0 {
			open()
			if k != nil {
				g.add(k.service, func(c *IssueKeyCounts) { c.Limited++ })
			}
			wait(d, "This address sends more errors than issues.sdk.address_rate allows. The SDK keeps to that by itself, and most drop what goes wrong meanwhile.")
			return
		}
	}
	if k == nil || !k.On || !issues.SetEnabled.Get(c, config.Instance) {
		no(http.StatusNotFound, "no_such_key", "Nothing takes errors here", "No service has this number, or it takes no errors from SDKs. Turn it on for the service (kild issues key <service> --on) and copy its DSN into SENTRY_DSN again. If it is on, errors are off for all of Kild: turn on issues.enabled.")
		return
	}
	refuse := func(status int, code, title, detail string) {
		g.add(k.service, func(c *IssueKeyCounts) { c.Refused++ })
		no(status, code, title, detail)
	}
	if !s.issueOriginMay(r, k, origin) {
		refuse(http.StatusForbidden, "origin_not_allowed", "This page may not send errors", "The page's address is not on the service's list. Add it (kild issues key <service> --origins), or empty the list to allow every page.")
		return
	}
	open()
	badKey := func() {
		refuse(http.StatusForbidden, "wrong_key", "Wrong key", "The key in the DSN is not this service's, or it was renewed and the old one has ended. Copy the DSN into SENTRY_DSN again (kild issues key <service>).")
	}
	broken := func(err error) {
		g.add(k.service, func(c *IssueKeyCounts) { c.Broken++ })
		var large *http.MaxBytesError
		switch {
		case errors.Is(err, envelope.ErrTooLarge), errors.As(err, &large):
			no(http.StatusRequestEntityTooLarge, "too_large", "Too large", "The request or its error is over issues.sdk.max_body, issues.sdk.max_unpacked or issues.sdk.max_event, or it has more than a hundred parts. Attachments and replays do not belong here: turn them off in the SDK.")
		case errors.Is(err, envelope.ErrEncoding):
			no(http.StatusUnsupportedMediaType, "unknown_encoding", "Unknown Content-Encoding", "Kild reads gzip, deflate, br and zstd.")
		case errors.Is(err, envelope.ErrBroken):
			no(http.StatusBadRequest, "not_an_envelope", "Not readable", "This is not what a Sentry SDK sends. Check that the SDK is a current version and that nothing between it and Kild changes the request.")
		default:
			no(http.StatusRequestTimeout, "too_slow", "The request did not arrive", "It broke off, or took longer than issues.sdk.read_timeout.")
		}
	}
	whole := &sentBody{r: http.MaxBytesReader(w, r.Body, int64(get(issues.SetSDKBody)))}
	var begun bytes.Buffer // what was read of the body to find the key
	most := get(issues.SetSDKParallel)
	key := envelope.Key(r)
	if key == "" && !bare {
		who := places("no key", k.service, address, most/4)
		if !g.enter(who) {
			g.add(k.service, func(c *IssueKeyCounts) { c.Limited++ })
			wait(5*time.Second, "Too many requests that do not say their key before the body are being read at once (issues.sdk.parallel). The SDK keeps to that by itself, and most drop what goes wrong meanwhile.")
			return
		}
		dsn, err := envelope.DSN(r.Header.Get("Content-Encoding"), io.TeeReader(whole, &begun))
		g.leave(who)
		if whole.err != nil { // it is not what was sent, but that it did not arrive
			err = whole.err
		}
		if err != nil {
			broken(err)
			return
		}
		key = envelope.KeyOf(dsn)
	}
	if !k.fits(key, now) {
		badKey()
		return
	}
	limited := func(d time.Duration, detail string) {
		g.add(k.service, func(c *IssueKeyCounts) { c.Limited++ })
		wait(d, detail)
	}
	rate, burst := float64(get(issues.SetSDKRate)), get(issues.SetSDKBurst)
	if d := g.services.Take(k.service, rate, burst, 1, now); d > 0 {
		limited(d, "This service gets more errors than issues.sdk.rate allows. The SDK keeps to that by itself, and most drop what goes wrong meanwhile.")
		return
	}
	who := places("", k.service, address, most)
	if !g.enter(who) {
		limited(5*time.Second, "Too many requests are being read at once (issues.sdk.parallel). The SDK keeps to that by itself, and most drop what goes wrong meanwhile.")
		return
	}
	defer g.leave(who)

	if _, err := begun.ReadFrom(whole); err != nil {
		broken(err)
		return
	}
	done := g.turn(r.Context(), k.service)
	if done == nil {
		limited(5*time.Second, "Kild is busy reading other errors. The SDK keeps to that by itself, and most drop what goes wrong meanwhile.")
		return
	}
	defer done()
	env, ev, cost, err := s.readIssue(r, begun.Bytes(), bare)
	g.services.Charge(k.service, cost)
	if err != nil {
		broken(err)
		return
	}
	// What Kild does not keep is stopped at its source: SDKs heed this header on any answer.
	h.Set("X-Sentry-Rate-Limits", issueLimits(issues.SetSDKUnwanted.Get(c, config.Instance), issueUnwanted))
	id := issueEventID(ev)
	answer := func() {
		writeIssueJSON(w, map[string]string{"id": id})
	}
	if env.Others > 0 {
		g.add(k.service, func(c *IssueKeyCounts) { c.Ignored += int64(env.Others) })
	}
	if ev == nil || g.known(k.service+id) {
		answer()
		return
	}
	country := ""
	if db, _ := s.analyticsGeo(); db != nil && ip.IsValid() {
		country = db.Country(ip)
	}
	switch err := s.issues().svc.SDK(k.service, ev, envelope.Clock(env.SentAt), country); {
	case errors.Is(err, issues.ErrBusy):
		h.Del("X-Sentry-Rate-Limits")
		limited(30*time.Second, "More errors are waiting than issues.sdk.queue.max allows. The SDK keeps to that by itself, and most drop what goes wrong meanwhile.")
		return
	case errors.Is(err, issues.ErrNoError):
		g.add(k.service, func(c *IssueKeyCounts) { c.Ignored++ })
	default:
		g.remember(k.service + id)
		g.add(k.service, func(c *IssueKeyCounts) { c.Received++; c.LastAt = now.UTC() })
	}
	answer()
}

// sentBody remembers why a body did not arrive: what unpacks it says only that something is missing.
type sentBody struct {
	r   io.Reader
	err error
}

func (b *sentBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.err = err
	}
	return n, err
}

func writeIssueJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v) // the client went away: nobody to tell
}

// issueUnwanted are the categories of everything but errors.
const issueUnwanted = "transaction;transaction_indexed;span;span_indexed;session;replay;replay_recording;profile;profile_chunk;profile_chunk_ui;monitor;attachment;feedback;user_report_v2;statsd;metric_bucket;trace_metric;log_item;log_byte;security"

// readIssue unpacks and reads a body. cost is what it took, in requests. The envelope is there also when its event is broken.
func (s *Server) readIssue(r *http.Request, body []byte, bare bool) (env *envelope.Envelope, ev *envelope.Event, cost float64, err error) {
	most, one := issues.SetSDKUnpacked.Get(s.cfg, config.Instance), issues.SetSDKEvent.Get(s.cfg, config.Instance)
	z, done, err := envelope.Unpack(r.Header.Get("Content-Encoding"), bytes.NewReader(body), int64(most))
	if err != nil {
		return nil, nil, 1, err
	}
	defer done()
	b, err := io.ReadAll(z)
	cost = float64(len(b)) / (1 << 20)
	if errors.Is(err, envelope.ErrTooLarge) {
		return nil, nil, cost, err
	}
	if err != nil {
		return nil, nil, cost, errors.Join(envelope.ErrBroken, err)
	}
	if bare {
		if env = (&envelope.Envelope{Event: b}); len(b) > one {
			return env, nil, cost, envelope.ErrTooLarge
		}
	} else if env, err = envelope.Read(b, one); err != nil {
		return nil, nil, cost, err
	}
	if env.Event == nil {
		return env, nil, cost, nil
	}
	cost += float64(len(env.Event)) / (64 << 10)
	if ev, err = envelope.Parse(env.Event, s.issues().svc.SDKLimits()); err == nil && ev.ID == "" {
		ev.ID = env.ID
	}
	return env, ev, cost, err
}

// issueEventID is the event's id when it is one, else a new one. It is only ever compared and answered.
func issueEventID(ev *envelope.Event) string {
	if ev != nil {
		id := strings.ToLower(strings.ReplaceAll(string(ev.ID), "-", ""))
		if b, err := hex.DecodeString(id); err == nil && len(b) == 16 {
			return id
		}
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// registerIssueIngest documents the two addresses.
func (s *Server) registerIssueIngest() {
	text := func(d string) *huma.Response { return &huma.Response{Description: d} }
	number := &huma.Param{Name: "number", In: "path", Required: true, Description: "The project number of the DSN.", Schema: &huma.Schema{Type: "integer", Format: "int64"}}
	key := &huma.Param{Name: "sentry_key", In: "query", Description: "The public key of the DSN. SDKs send it here, in the header X-Sentry-Auth, or in the envelope's own DSN.", Schema: &huma.Schema{Type: "string"}}
	for _, a := range []struct{ id, path, kind, what string }{
		{"send-errors", "/api/{number}/envelope/", "application/x-sentry-envelope", "Sentry's envelope format. One error per envelope is kept; traces, sessions, replays and the rest are counted and dropped."},
		{"send-error", "/api/{number}/store/", "application/json", "The older address: the body is one event."},
	} {
		s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: a.id, Method: http.MethodPost, Path: a.path, Tags: []string{"Issues"},
			Summary: "Send errors with a Sentry SDK", Security: []map[string][]string{},
			Description: a.what + " Nobody calls this by hand: give an SDK the DSN of get-errors-key. The body may be packed with gzip, deflate, br or zstd. Pages of other sites may call it, unless the service names those that may. " +
				"A header X-Sentry-Rate-Limits says what not to send, as Sentry documents it.",
			Parameters:  []*huma.Param{number, key},
			RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{a.kind: {Schema: &huma.Schema{Type: "string", Format: "binary"}}}},
			Responses: map[string]*huma.Response{"200": text("Taken. The body has the event's id."), "400": text("Not readable."), "403": text("Wrong key, or a page that may not send."), "404": text("No service takes errors here."),
				"413": text("Too large."), "429": text("Wait as long as Retry-After says.")}})
	}
}
