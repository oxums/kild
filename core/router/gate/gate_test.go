package gate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/router"
)

// clock is a fake clock that carries a monotonic reading (time.Now's), so
// Sub between its values behaves as the limiter's real input does.
type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock               { return &clock{t: time.Now()} }
func cfgJSON(t *testing.T, c Config) string {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Edge case 1: exactly at the burst, one over, and after one emission interval.
func TestGCRATable(t *testing.T) {
	c := newClock()
	l := NewLimiter(100)
	k := KeyOf("a")
	T := 100 * time.Millisecond // 10 per second
	for i := range 5 {
		if v := l.Take(k, T, 5, c.now(), 0); !v.Allowed || v.Remaining != 4-i {
			t.Fatalf("request %d of a burst of 5: %+v", i+1, v)
		}
	}
	v := l.Take(k, T, 5, c.now(), 0)
	if v.Allowed || v.Wait != T {
		t.Fatalf("the 6th at once must wait one interval, got %+v", v)
	}
	if p := l.Peek(k, T, 5, c.now()); p.Allowed {
		t.Fatal("a refused request must not have been counted")
	}
	c.add(T - time.Millisecond)
	if v := l.Take(k, T, 5, c.now(), 0); v.Allowed {
		t.Fatalf("just before one interval: %+v", v)
	}
	c.add(time.Millisecond)
	if v := l.Take(k, T, 5, c.now(), 0); !v.Allowed || v.Remaining != 0 {
		t.Fatalf("after one interval exactly one more: %+v", v)
	}
	if v := l.Take(k, T, 5, c.now(), 0); v.Allowed {
		t.Fatal("and only one")
	}
	c.add(5 * T)
	if v := l.Take(k, T, 5, c.now(), 0); !v.Allowed || v.Remaining != 4 {
		t.Fatalf("a full bucket again after burst*T: %+v", v)
	}
}

// Edge case 2: the wall clock goes back; the limiter neither refills nor locks out.
func TestGCRAMonotonic(t *testing.T) {
	c := newClock()
	l := NewLimiter(100)
	k := KeyOf("b")
	for range 3 {
		l.Take(k, time.Second, 3, c.now(), 0)
	}
	// A time read after the wall clock was set back an hour: no monotonic
	// reading survives Round(0), so Sub uses the wall clock and goes back.
	back := c.now().Round(0).Add(-time.Hour)
	if v := l.Take(k, time.Second, 3, back, 0); v.Allowed {
		t.Fatal("a clock going back must not refill the bucket")
	}
	c.add(time.Second) // the real clock moved on
	if v := l.Take(k, time.Second, 3, c.now(), 0); !v.Allowed {
		t.Fatalf("one interval later one request passes, not an hour of lock-out: %+v", v)
	}
}

// Edge case 3: the key map is full: new keys pass and are counted; memory stays bounded.
func TestKeyCapFailsOpen(t *testing.T) {
	c := newClock()
	l := NewLimiter(10)
	for i := range 10 {
		l.Take(KeyOf("k", string(rune('a'+i))), time.Minute, 1, c.now(), 0)
	}
	for i := range 1000 {
		if v := l.Take(KeyOf("new", string(rune(i))), time.Minute, 1, c.now(), 0); !v.Allowed || !v.Overflowed {
			t.Fatalf("a new key over the cap must pass and be flagged: %+v", v)
		}
	}
	if l.Keys() != 10 || l.Overflow() != 1000 {
		t.Fatalf("keys %d (want 10), overflow %d (want 1000)", l.Keys(), l.Overflow())
	}
	// Once the buckets are full again they are swept and new keys count.
	c.add(2 * time.Minute)
	if v := l.Take(KeyOf("later"), time.Minute, 1, c.now(), 0); v.Overflowed {
		t.Fatalf("expired buckets must make room: %+v", v)
	}
	if l.Keys() != 1 {
		t.Fatalf("after the sweep one key is held, got %d", l.Keys())
	}
}

func rlRule(key string, rate, burst int, over string) router.Rule {
	return router.Rule{ID: "rl", Then: router.Action{Type: "rate_limit", Key: key, Rate: rate, Per: "minute", Burst: burst, Over: over}}
}

func greq(ip string, h http.Header) router.GateRequest {
	if h == nil {
		h = http.Header{}
	}
	return router.GateRequest{Method: "GET", Host: "app.test", Path: "/", IP: ip, Header: h}
}

// Edge case 4: IPv6 clients moving inside one /64 share a bucket; another /64 has its own.
func TestIPv6Prefix(t *testing.T) {
	g := New()
	raw := cfgJSON(t, Config{Resource: "res_a"})
	f := g.Func("r1", raw, false)
	rule := rlRule("ip", 2, 2, "")
	for _, ip := range []string{"2001:db8:1:2::1", "2001:db8:1:2:ffff::9"} {
		if a := f(rule, greq(ip, nil)); a.Status != 0 {
			t.Fatalf("%s: %+v", ip, a)
		}
	}
	if a := f(rule, greq("2001:db8:1:2:aaaa::1", nil)); a.Status != 429 {
		t.Fatalf("a third address in the same /64 must share the bucket: %+v", a)
	}
	if a := f(rule, greq("2001:db8:1:3::1", nil)); a.Status != 0 {
		t.Fatalf("another /64 is another bucket: %+v", a)
	}
}

// Edge case 5: X-Forwarded-For sent by the client does not choose the bucket:
// the gate keys on the address the router trusts (GateRequest.IP).
func TestKeyIgnoresUntrustedForwarded(t *testing.T) {
	g := New()
	f := g.Func("r1", cfgJSON(t, Config{Resource: "res_a"}), false)
	rule := rlRule("ip", 1, 1, "")
	if a := f(rule, greq("198.51.100.7", http.Header{"X-Forwarded-For": {"203.0.113.1"}})); a.Status != 0 {
		t.Fatal(a)
	}
	if a := f(rule, greq("198.51.100.7", http.Header{"X-Forwarded-For": {"203.0.113.2"}})); a.Status != 429 {
		t.Fatalf("a new X-Forwarded-For must not give a fresh bucket: %+v", a)
	}
	// And the reserved-path proxy drops it before the core sees it.
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.Header.Get("X-Forwarded-For") + "|" + r.Header.Get(HeaderClientIP) + "|" + r.Header.Get(HeaderResource)))
	}))
	defer core.Close()
	cfg := &Config{Resource: "res_a", Core: strings.TrimPrefix(core.URL, "http://"), Token: "t"}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "http://app.test/.kild/challenge", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	req.Header.Set(HeaderResource, "res_evil")
	Forward(cfg, "198.51.100.7", "https").ServeHTTP(rec, req)
	if got := rec.Body.String(); got != "|198.51.100.7|res_a" {
		t.Fatalf("the core got %q", got)
	}
}

// Edge case 6: the key header is missing: the client address is the key.
func TestHeaderKeyFallback(t *testing.T) {
	g := New()
	f := g.Func("r1", cfgJSON(t, Config{Resource: "res_a"}), false)
	rule := rlRule("header:X-Api-Key", 1, 1, "")
	if a := f(rule, greq("192.0.2.1", http.Header{"X-Api-Key": {"one"}})); a.Status != 0 {
		t.Fatal(a)
	}
	if a := f(rule, greq("192.0.2.1", http.Header{"X-Api-Key": {"two"}})); a.Status != 0 {
		t.Fatalf("another key value is another bucket: %+v", a)
	}
	if a := f(rule, greq("192.0.2.1", nil)); a.Status != 0 {
		t.Fatalf("no header: the address's own bucket, still empty: %+v", a)
	}
	if a := f(rule, greq("192.0.2.1", nil)); a.Status != 429 {
		t.Fatalf("no header twice from one address: limited by address: %+v", a)
	}
	label, _ := router.Bucket(rule.Then, "192.0.2.1", http.Header{}, 64)
	if label != "address" {
		t.Fatalf("label %q", label)
	}
}

// Edge case 7: ApplyRoutes with unchanged rules keeps the counters (the
// limiter lives in the gate, keyed by route, rule id and numbers); a
// changed rule starts afresh.
func TestApplyKeepsCounters(t *testing.T) {
	g := New()
	raw := cfgJSON(t, Config{Resource: "res_a"})
	rule := rlRule("ip", 1, 1, "")
	g.Func("r1", raw, false)(rule, greq("192.0.2.1", nil))
	// A reload: the same gate, a freshly built func (and config re-parsed).
	raw2 := cfgJSON(t, Config{Resource: "res_a", Clearance: 60})
	if a := g.Func("r1", raw2, false)(rule, greq("192.0.2.1", nil)); a.Status != 429 {
		t.Fatalf("the counter must survive the reload: %+v", a)
	}
	changed := rlRule("ip", 2, 1, "")
	if a := g.Func("r1", raw2, false)(changed, greq("192.0.2.1", nil)); a.Status != 0 {
		t.Fatalf("a changed rate starts a new bucket: %+v", a)
	}
}

// Edge case 12: cookies signed with the previous key stay valid until they expire.
func TestCookieKeyRotation(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	old, cur := NewKey("k1"), NewKey("k2")
	v := Sign(old, "hello", now.Add(time.Hour))
	if p, k, ok := Verify([]Key{cur, old}, v, now); !ok || p != "hello" || k.ID != "k1" {
		t.Fatal("the previous key must still verify during a rotation")
	}
	if _, _, ok := Verify([]Key{cur}, v, now); ok {
		t.Fatal("once the old key is dropped its cookies stop working")
	}
	if _, _, ok := Verify([]Key{cur, old}, v, now.Add(time.Hour)); ok {
		t.Fatal("expired")
	}
	forged := strings.Replace(v, ".k1.", ".k2.", 1)
	if _, _, ok := Verify([]Key{cur, old}, forged, now); ok {
		t.Fatal("a key id swap must fail the MAC")
	}
	tampered := Sign(old, "hello", now.Add(time.Hour))
	tampered = "aGVsbG8x" + tampered[strings.Index(tampered, "."):]
	if _, _, ok := Verify([]Key{old}, tampered, now); ok {
		t.Fatal("a changed payload must fail the MAC")
	}
}

// Edge case 16: more requests to slow down than gate.rate.max_delayed: 429.
func TestDelayCap(t *testing.T) {
	g := New()
	c := newClock()
	g.Now = c.now
	release := make(chan struct{})
	var slept sync.WaitGroup
	g.Sleep = func(time.Duration) { slept.Done(); <-release }
	raw := cfgJSON(t, Config{Resource: "res_a", Rate: Rate{MaxDelayed: 2, MaxDelayMs: 60_000}})
	rule := rlRule("ip", 60, 1, "delay") // one a second
	f := g.Func("r1", raw, false)
	if a := f(rule, greq("192.0.2.1", nil)); a.Status != 0 || a.Delay != 0 {
		t.Fatal(a)
	}
	slept.Add(2)
	got := make(chan router.GateAnswer, 2)
	for range 2 {
		go func() { got <- f(rule, greq("192.0.2.1", nil)) }()
	}
	slept.Wait() // two are held now
	if a := f(rule, greq("192.0.2.1", nil)); a.Status != 429 {
		t.Fatalf("a third while two are held must be rejected: %+v", a)
	}
	close(release)
	for range 2 {
		if a := <-got; a.Status != 0 || a.Tag != "delayed" || a.Delay <= 0 {
			t.Fatalf("held requests carry on: %+v", a)
		}
	}
	if g.Delayed() != 0 {
		t.Fatal("the budget must be given back")
	}
	// Over max_delay: rejected at once, never held.
	raw = cfgJSON(t, Config{Resource: "res_a", Rate: Rate{MaxDelayMs: 500}})
	g.Sleep = func(time.Duration) { t.Fatal("must not hold a request past max_delay") }
	if a := g.Func("r2", raw, false)(rule, greq("192.0.2.9", nil)); a.Status != 0 {
		t.Fatal(a)
	}
	if a := g.Func("r2", raw, false)(rule, greq("192.0.2.9", nil)); a.Status != 429 {
		t.Fatalf("a wait of a second over a max_delay of 500ms: 429, got %+v", a)
	}
}

func clearanceFor(k Key, resource, ip string, issued time.Time) string {
	return Sign(k, Clearance{Resource: resource, Issued: issued.Unix(), Address: AddressTag(k, ip)}.String(), issued.Add(24*time.Hour))
}

// Edge case 18: a clearance tied to the address and the visitor changes network: challenged again.
func TestClearanceBoundAddress(t *testing.T) {
	g := New()
	c := newClock()
	g.Now = c.now
	k := NewKey("k1")
	raw := cfgJSON(t, Config{Resource: "res_a", Keys: []Key{k}, Clearance: 3600})
	bound := router.Rule{ID: "ch", Then: router.Action{Type: "challenge", BindAddress: true}}
	loose := router.Rule{ID: "ch", Then: router.Action{Type: "challenge"}}
	cookie := http.Header{"Cookie": {ClearanceCookie + "=" + clearanceFor(k, "res_a", "192.0.2.1", c.now())}, "Accept": {"text/html"},
		"User-Agent": {"Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0"}}
	f := g.Func("r1", raw, false)
	if a := f(bound, greq("192.0.2.1", cookie)); a.Status != 0 || a.Tag != "cleared" {
		t.Fatalf("same address: %+v", a)
	}
	if a := f(bound, greq("198.51.100.1", cookie)); a.Status != 302 {
		t.Fatalf("another address with a bound rule: challenged again, got %+v", a)
	}
	if a := f(loose, greq("198.51.100.1", cookie)); a.Status != 0 {
		t.Fatalf("an unbound rule accepts it from anywhere: %+v", a)
	}
	other := http.Header{"Cookie": {ClearanceCookie + "=" + clearanceFor(k, "res_b", "192.0.2.1", c.now())}}
	if a := f(loose, greq("192.0.2.1", other)); a.Status == 0 {
		t.Fatal("a clearance earned on another service must not count here")
	}
	c.add(time.Hour)
	if a := f(loose, greq("192.0.2.1", cookie)); a.Status == 0 {
		t.Fatal("past challenge.clearance it must be challenged again")
	}
}

type denyAll struct{ name string }

func (d denyAll) Decide(r *Request) *router.GateAnswer {
	if strings.HasPrefix(r.Path, "/private") {
		return &router.GateAnswer{Status: 401, Tag: "denied", Body: d.name}
	}
	return nil
}

// The extension point access and waf use: checks run in their order, only
// for routes whose config names them.
func TestChecksOrder(t *testing.T) {
	RegisterCheck("test-late", 99, func(json.RawMessage) (Check, error) { return denyAll{"late"}, nil })
	RegisterCheck("test-early", 1, func(json.RawMessage) (Check, error) { return denyAll{"early"}, nil })
	g := New()
	both := cfgJSON(t, Config{Resource: "r", Checks: map[string]json.RawMessage{"test-late": json.RawMessage("{}"), "test-early": json.RawMessage("{}")}})
	r := greq("192.0.2.1", nil)
	r.Path = "/private/x"
	if a := g.Checks("r1", both, r, ""); a == nil || a.Body != "early" {
		t.Fatalf("the earlier check decides first: %+v", a)
	}
	late := cfgJSON(t, Config{Resource: "r", Checks: map[string]json.RawMessage{"test-late": json.RawMessage("{}")}})
	if a := g.Checks("r1", late, r, ""); a == nil || a.Body != "late" {
		t.Fatalf("%+v", a)
	}
	if a := g.Checks("r1", cfgJSON(t, Config{Resource: "r"}), r, ""); a != nil {
		t.Fatal("a route naming no check runs none")
	}
}

// Edge case 19: rules before a rate limit change the request it sees, in
// rule order (a rewrite before it moves the request into another bucket's
// condition; a header set before it is the key).
func TestRateLimitOrder(t *testing.T) {
	g := New()
	raw := cfgJSON(t, Config{Resource: "res_a"})
	rules := []router.Rule{
		{ID: "tag", Then: router.Action{Type: "headers", Headers: []router.HeaderOp{{Where: "request", Name: "X-Tenant", Value: "acme"}}}},
		{ID: "rw", When: &router.Cond{Field: "path", Op: "prefix", Value: "/old"}, Then: router.Action{Type: "rewrite", Path: "/api"}},
		{ID: "rl", When: &router.Cond{Field: "path", Op: "prefix", Value: "/api"}, Then: router.Action{Type: "rate_limit", Key: "header:X-Tenant", Rate: 1, Burst: 1}},
	}
	if err := router.Validate(rules, router.Limits{}, router.Caps{}, nil); err != nil {
		t.Fatal(err)
	}
	run := func(path, ip string) *router.Result {
		res, err := router.EvaluateGate(rules, router.Request{URL: "https://app.test" + path, IP: ip}, g.Func("r1", raw, false))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := run("/old/x", "192.0.2.1"); res.Outcome != "service" {
		t.Fatalf("first request: %+v", res)
	}
	// Another address, same tenant set by the earlier rule: same bucket.
	if res := run("/old/y", "192.0.2.2"); res.Outcome != "rate_limit" || res.Status != 429 || res.Gate != "rate_limited" || res.ResponseHeaders["Retry-After"] == "" {
		t.Fatalf("the rewritten path and the header the earlier rules set must reach the rate limit: %+v", res)
	}
	if res := run("/other", "192.0.2.3"); res.Outcome != "service" {
		t.Fatalf("a path the rate limit's condition does not match: %+v", res)
	}
}

// The RateLimit fields follow draft-ietf-httpapi-ratelimit-headers-12.
func TestRejectHeaders(t *testing.T) {
	a := Reject(router.Action{Type: "rate_limit", Rate: 100, Per: "minute"}, Verdict{Wait: 1500 * time.Millisecond, Reset: 59 * time.Second}, time.Minute,
		greq("192.0.2.1", http.Header{"Accept": {"application/json"}}))
	if a.Status != 429 || a.Headers["Retry-After"] != "2" || a.Headers["RateLimit-Policy"] != `"kild";q=100;w=60` || a.Headers["RateLimit"] != `"kild";a=0;w=59` ||
		!strings.Contains(a.Body, `"retryAfter":2`) {
		t.Fatalf("%+v", a)
	}
}

// Over a limit with over=challenge: a cleared visitor passes, others are challenged.
func TestOverChallenge(t *testing.T) {
	g := New()
	k := NewKey("k1")
	raw := cfgJSON(t, Config{Resource: "res_a", Keys: []Key{k}, Clearance: 3600})
	rule := rlRule("ip", 1, 1, "challenge")
	f := g.Func("r1", raw, false)
	f(rule, greq("192.0.2.1", nil))
	if a := f(rule, greq("192.0.2.1", http.Header{"Accept": {"application/json"}})); a.Status != 403 || a.Headers[router.ChallengeHeader] != "required" {
		t.Fatalf("%+v", a)
	}
	ck := http.Header{"Cookie": {ClearanceCookie + "=" + clearanceFor(k, "res_a", "192.0.2.1", time.Now())}}
	if a := f(rule, greq("192.0.2.1", ck)); a.Status != 0 || a.Tag != "cleared" {
		t.Fatalf("%+v", a)
	}
}

// Edge case 17 (gate side): only paths under the reserved prefix are reserved.
func TestReservedPrefix(t *testing.T) {
	c := &Config{}
	for p, want := range map[string]bool{"/.kild": true, "/.kild/challenge": true, "/.kildx": false, "/a/.kild/x": false} {
		if c.IsReserved(p) != want {
			t.Errorf("%s: want %v", p, want)
		}
	}
	c.Reserved = "/_edge/"
	if !c.IsReserved("/_edge/challenge") || c.IsReserved("/.kild/challenge") {
		t.Fatal("router.reserved_path must move the prefix")
	}
}
