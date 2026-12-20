package challenge

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// fakeCap is a Cap server: "good-*" tokens pass once, anything else is not
// found; down answers 503.
type fakeCap struct {
	*httptest.Server
	down  atomic.Bool
	mu    sync.Mutex
	used  map[string]bool
	calls atomic.Int32
}

func newFakeCap(t *testing.T) *fakeCap {
	f := &fakeCap{used: map[string]bool{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		if f.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/sk/siteverify":
			var in struct{ Secret, Response string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			w.Header().Set("Content-Type", "application/json")
			if in.Secret != "sec" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"success":false,"error":"Invalid site key or secret"}`))
				return
			}
			f.mu.Lock()
			ok := strings.HasPrefix(in.Response, "good") && !f.used[in.Response]
			f.used[in.Response] = true
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"success":false,"error":"Token not found"}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/sk/challenge":
			_, _ = w.Write([]byte(`{"challenge":{"c":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

type sent struct {
	mu sync.Mutex
	n  []notify.Notification
	ch chan struct{}
}

func (s *sent) Send(_ context.Context, n notify.Notification) error {
	s.mu.Lock()
	s.n = append(s.n, n)
	s.mu.Unlock()
	s.ch <- struct{}{}
	return nil
}

type env struct {
	svc  *Service
	cfg  *config.Resolver
	pid  string
	cap  *fakeCap
	sent *sent
	now  time.Time
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	if err := st.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	e := &env{cfg: cfg, pid: p.ID, cap: newFakeCap(t), sent: &sent{ch: make(chan struct{}, 16)}, now: time.Unix(1_800_000_000, 0)}
	e.svc = New(st, cfg, e.sent, slog.New(slog.DiscardHandler))
	e.svc.now = func() time.Time { return e.now }
	if _, err := e.svc.Set(ctx, st, Scope{Kind: "workspace", ID: ws.ID}, &Provider{URL: e.cap.URL + "/", SiteKey: "sk", Secret: "sec"}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) do(method, target string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	var r *http.Request
	if form != nil {
		r = httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	r.Header.Set(gate.HeaderToken, e.svc.Token())
	r.Header.Set(gate.HeaderProject, e.pid)
	r.Header.Set(gate.HeaderClientIP, "203.0.113.7")
	r.Header.Set(gate.HeaderProto, "https")
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	e.svc.ServeHTTP(w, r)
	return w
}

func cookieOf(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// page opens the challenge page and returns its nonce cookie.
func (e *env) page(t *testing.T) *http.Cookie {
	t.Helper()
	w := e.do("GET", "/.kild/challenge?rd=%2Fcart", nil)
	c := cookieOf(w, gate.NonceCookie)
	if w.Code != 200 || c == nil || !strings.Contains(w.Body.String(), "cap-widget") || !strings.Contains(w.Body.String(), c.Value) {
		t.Fatalf("page: %d %v\n%s", w.Code, c, w.Body.String())
	}
	if !c.HttpOnly || !c.Secure || c.Path != "/.kild/challenge" {
		t.Fatalf("nonce cookie flags: %+v", c)
	}
	return c
}

func (e *env) verify(nonce *http.Cookie, formNonce, token, rd string) *httptest.ResponseRecorder {
	f := url.Values{"nonce": {formNonce}, "cap-token": {token}, "rd": {rd}}
	if nonce == nil {
		return e.do("POST", "/.kild/challenge/verify", f)
	}
	return e.do("POST", "/.kild/challenge/verify", f, nonce)
}

// cleared checks a clearance cookie the way a router does.
func (e *env) cleared(t *testing.T, w *httptest.ResponseRecorder, ip string) bool {
	t.Helper()
	c := cookieOf(w, gate.ClearanceCookie)
	if c == nil {
		return false
	}
	keys, err := e.svc.Keys(context.Background(), []string{e.pid})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &gate.Config{Resource: "res_1", Keys: keys[e.pid]}
	h := http.Header{}
	h.Add("Cookie", c.Name+"="+c.Value)
	rule := router.Rule{Then: router.Action{Type: "challenge", BindAddress: true}}
	return gate.Cleared(cfg, rule, router.GateRequest{IP: ip, Header: h}, e.now)
}

// Edge case 8: a browser that refuses cookies gets a page saying so, not
// another round of the challenge.
func TestChallengeNoLoop(t *testing.T) {
	e := setup(t)
	nonce := e.page(t)
	w := e.verify(nil, nonce.Value, "good-1", "/cart")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Cookies are needed") || w.Header().Get("Location") != "" {
		t.Fatalf("no cookie: %d %q", w.Code, w.Header().Get("Location"))
	}
	if e.cap.calls.Load() != 0 {
		t.Fatal("Cap was asked without a nonce")
	}
}

// Edge case 9: rd can only send the visitor to a path on the same host.
func TestChallengeRedirectSafe(t *testing.T) {
	for in, want := range map[string]string{
		"/cart?x=1": "/cart?x=1", "": "/", "//evil.example": "/", "///evil.example": "/", "https://evil.example/": "/",
		"/\\evil.example": "/", "\\\\evil.example": "/", "javascript:alert(1)": "/", "evil.example": "/",
		"/ok\r\nSet-Cookie: x=1": "/", "/.kild/challenge": "/", "/.kild": "/", "/.kildfoo": "/.kildfoo",
	} {
		if got := SafeRedirect(in, "/.kild"); got != want {
			t.Errorf("SafeRedirect(%q) = %q, want %q", in, got, want)
		}
	}
	e := setup(t)
	nonce := e.page(t)
	w := e.verify(nonce, nonce.Value, "good-2", "//evil.example/steal")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("verify: %d %q", w.Code, w.Header().Get("Location"))
	}
	// The page itself carries a cleaned rd.
	w = e.do("GET", "/.kild/challenge?rd=https%3A%2F%2Fevil.example", nil)
	if strings.Contains(w.Body.String(), "evil.example") {
		t.Fatal("page kept a foreign rd")
	}
}

// Edge case 11: Cap says no, a token is replayed from another browser, or
// the nonce does not match: refused with a retry, no clearance.
func TestChallengeNonce(t *testing.T) {
	e := setup(t)
	nonce := e.page(t)
	if w := e.verify(nonce, "other", "good-3", "/cart"); w.Code != http.StatusForbidden || cookieOf(w, gate.ClearanceCookie) != nil {
		t.Fatalf("mismatched nonce: %d", w.Code)
	}
	if w := e.verify(nonce, nonce.Value, "forged", "/cart"); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "Try again") || cookieOf(w, gate.ClearanceCookie) != nil {
		t.Fatalf("Cap said no: %d", w.Code)
	}
	w := e.verify(nonce, nonce.Value, "good-4", "/cart")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/cart" || !e.cleared(t, w, "203.0.113.7") {
		t.Fatalf("pass: %d %q", w.Code, w.Header().Get("Location"))
	}
	if c := cookieOf(w, gate.NonceCookie); c == nil || c.MaxAge >= 0 {
		t.Fatal("the nonce cookie was not cleared")
	}
	if e.cleared(t, w, "198.51.100.1") {
		t.Fatal("an address-bound clearance passed from another address")
	}
	// The same token from another browser (its own nonce): single use at Cap.
	other := e.page(t)
	if w := e.verify(other, other.Value, "good-4", "/cart"); w.Code != http.StatusForbidden || cookieOf(w, gate.ClearanceCookie) != nil {
		t.Fatalf("replayed token: %d", w.Code)
	}
	// A request without the router's token sees nothing.
	r := httptest.NewRequest("GET", "/.kild/challenge", nil)
	rec := httptest.NewRecorder()
	e.svc.ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound || cookieOf(rec, gate.NonceCookie) != nil {
		t.Fatalf("no token: %d", rec.Code)
	}
}

// Edge case 10: Cap unreachable: visitors pass (allow), the breaker opens
// after challenge.breaker.failures and skips Cap, one alert goes out; after
// the cooldown Cap is tried again and closes it.
func TestCapBreaker(t *testing.T) {
	e := setup(t)
	e.cap.down.Store(true)
	for i := range 5 {
		if e.svc.Open(e.cap.URL) {
			t.Fatalf("breaker open after %d failures", i)
		}
		nonce := e.page(t) // the page itself is served while the breaker is closed
		w := e.verify(nonce, nonce.Value, "good-x", "/cart")
		if w.Code != http.StatusSeeOther || cookieOf(w, gate.ClearanceCookie) == nil {
			t.Fatalf("attempt %d: %d (allow should pass)", i, w.Code)
		}
	}
	if !e.svc.Open(e.cap.URL) {
		t.Fatal("breaker still closed after 5 failures")
	}
	calls := e.cap.calls.Load()
	// Open: the page clears at once without asking Cap.
	w := e.do("GET", "/.kild/challenge?rd=%2Fa", nil)
	if w.Code != http.StatusSeeOther || cookieOf(w, gate.ClearanceCookie) == nil || e.cap.calls.Load() != calls {
		t.Fatalf("open breaker: %d, Cap calls %d → %d", w.Code, calls, e.cap.calls.Load())
	}
	select {
	case <-e.sent.ch:
	case <-time.After(5 * time.Second):
		t.Fatal("no alert")
	}
	select {
	case <-e.sent.ch:
		t.Fatal("a second alert")
	case <-time.After(100 * time.Millisecond):
	}
	if n := e.sent.n[0]; n.Event != "challenge.unreachable" || n.DedupKey == "" {
		t.Fatalf("alert: %+v", n)
	}
	// block: a try-again page instead.
	if err := e.cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetOnUnreachable.Key, "block", "test"); err != nil {
		t.Fatal(err)
	}
	w = e.do("GET", "/.kild/challenge?rd=%2Fa", nil)
	if w.Code != http.StatusServiceUnavailable || cookieOf(w, gate.ClearanceCookie) != nil || w.Header().Get("Retry-After") == "" {
		t.Fatalf("block: %d", w.Code)
	}
	// After the cooldown Cap is asked again; it answers and the breaker closes.
	e.cap.down.Store(false)
	e.now = e.now.Add(31 * time.Second)
	nonce := e.page(t)
	if w := e.verify(nonce, nonce.Value, "good-5", "/cart"); w.Code != http.StatusSeeOther || e.svc.Open(e.cap.URL) {
		t.Fatalf("closed again: %d open=%v", w.Code, e.svc.Open(e.cap.URL))
	}
}
