package peerauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/peers"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/teams/teamstest"
	"github.com/lu2000luk/kild/core/tokens"
)

// The whole way through real servers, with the unchanged go-oidc, is core/api/ops_peerauth_test.go. Here
// are the refusals and what needs a clock.

const (
	base    = "https://main.example.com"
	idMain  = "ins_00000000000000000000000001"
	idThere = "ins_00000000000000000000000002"
	idThird = "ins_00000000000000000000000003"
)

var inst = config.Ref{Scope: config.ScopeInstance}

type world struct {
	*Service
	env *teamstest.Env
	now time.Time
	who *auth.Principal // the user, signed in with a password
}

func newWorld(t *testing.T) *world {
	t.Helper()
	t.Parallel()
	w := &world{env: teamstest.New(t), now: time.Now()}
	w.env.Set(t, inst, "peers.signin.issue", true)
	now := func() time.Time { return w.now }
	p := peers.New(peers.Options{Store: w.env.St, Config: w.env.Cfg, Self: func(context.Context) string { return idMain }, Name: func() string { return "Frankfurt" }, Now: now})
	p.Loopback = true
	w.Service = New(Options{Store: w.env.St, Config: w.env.Cfg, Auth: w.env.Auth, Peers: p, Jobs: jobs.New(w.env.St, w.env.Cfg), BaseURL: func() string { return base }, Now: now})
	w.who = w.signsIn(t, w.env.User)
	return w
}

func (w *world) signsIn(t *testing.T, u *domain.User) *auth.Principal {
	t.Helper()
	p, _, err := w.env.Auth.Login(t.Context(), u.Email, teamstest.Password, auth.Meta{IP: "192.0.2.1"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (w *world) owner(t *testing.T) *auth.Principal { return w.env.P(t, w.env.Owner) }

// other is an instance on the page.
type other struct {
	w        *world
	srv      *httptest.Server
	instance string
	peer     *peers.Peer
	client   string // what it is called in OpenID Connect
	secret   string

	mu    sync.Mutex
	down  bool
	heard []string // logout tokens
	hears func()   // runs before it answers one
}

func (w *world) other(t *testing.T, instance string) *other {
	t.Helper()
	o := &other{w: w, instance: instance}
	o.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		defer o.mu.Unlock()
		switch {
		case o.down:
			panic(http.ErrAbortHandler)
		case r.URL.Path == sso.MainLogoutPath:
			if o.heard = append(o.heard, r.PostFormValue("logout_token")); o.hears != nil {
				o.hears()
			}
		default:
			rw.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(rw).Encode(peers.Health{Status: "ok", Version: "0.5.0", Instance: instance})
		}
	}))
	t.Cleanup(o.srv.Close)
	var err error
	if o.peer, err = w.o.Peers.Add(t.Context(), w.env.Owner.ID, o.srv.URL, "Basel "+instance[len(instance)-1:]); err != nil {
		t.Fatal(err)
	}
	return o
}

func (o *other) goes(down bool) { o.mu.Lock(); defer o.mu.Unlock(); o.down = down }

func (o *other) meanwhile(do func()) { o.mu.Lock(); defer o.mu.Unlock(); o.hears = do }

func (o *other) told() []string { o.mu.Lock(); defer o.mu.Unlock(); return slices.Clone(o.heard) }

func (o *other) callback() string { return o.srv.URL + "/v1/sso/main/callback" }

// offer is what a new setup code says.
func (o *other) offer(t *testing.T) *sso.SetupCode {
	t.Helper()
	f, err := o.w.Offer(o.w.env.Ctx(o.w.env.Owner), o.w.owner(t), o.peer.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(f.Code, "kild_main_"))
	var c sso.SetupCode
	if err != nil || json.Unmarshal(b, &c) != nil || c.Issuer != base+"/v1/peers/issuer" || !strings.Contains(f.Command, f.Code) || f.Page != o.srv.URL+"/settings/instances?main=true" {
		t.Fatalf("%+v %v", f, err)
	}
	return &c
}

// asks is the question of its server.
func (o *other) asks(client, secret string, change func(*sso.Hello)) (*sso.HelloAnswer, error) {
	q := sso.Hello{ClientID: client, Secret: secret, Instance: o.instance, Callback: o.callback(), Nonce: "0123456789abcdef", SessionSeconds: 7 * 24 * 3600}
	if change != nil {
		change(&q)
	}
	return o.w.Register(context.Background(), q)
}

func (o *other) joins(t *testing.T) *other {
	t.Helper()
	c := o.offer(t)
	a, err := o.asks(c.ClientID, c.Secret, nil)
	if err != nil || a.Secret == "" || a.Instance != idMain || a.Name != "Frankfurt" || a.Issuer != c.Issuer {
		t.Fatalf("%+v %v", a, err)
	}
	o.client, o.secret = c.ClientID, a.Secret
	return o
}

var verifier = strings.Repeat("v", 43)

func (o *other) question(change func(url.Values)) url.Values {
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"response_type": {"code"}, "client_id": {o.client}, "redirect_uri": {o.callback()}, "scope": {"openid email"}, "state": {"the state"}, "nonce": {"the nonce"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	if change != nil {
		change(q)
	}
	return q
}

// authorize sends p's browser and returns where it goes on to.
func (o *other) authorize(t *testing.T, p *auth.Principal, change func(url.Values)) (*Asked, url.Values) {
	t.Helper()
	a, err := o.w.Authorize(t.Context(), p, o.question(change))
	if err != nil {
		t.Fatal(err)
	}
	if a.To == "" {
		return a, nil
	}
	to, err := url.Parse(a.To)
	if err != nil || !strings.HasPrefix(a.To, o.callback()+"?") || to.Query().Get("iss") != base+"/v1/peers/issuer" || to.Query().Get("state") != "the state" {
		t.Fatalf("it goes on to %s %v", a.To, err)
	}
	return a, to.Query()
}

func (o *other) code(t *testing.T, p *auth.Principal) string {
	t.Helper()
	_, q := o.authorize(t, p, nil)
	if q.Get("code") == "" {
		t.Fatalf("no code: %v", q)
	}
	return q.Get("code")
}

func (o *other) fetch(code string, change func(url.Values)) (*TokenAnswer, error) {
	f := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {o.callback()}, "code_verifier": {verifier}}
	if change != nil {
		change(f)
	}
	return o.w.Token(context.Background(), o.client, o.secret, true, f)
}

// visits signs p in there.
func (o *other) visits(t *testing.T, p *auth.Principal) string {
	t.Helper()
	a, err := o.fetch(o.code(t, p), nil)
	if err != nil {
		t.Fatal(err)
	}
	return a.IDToken
}

func code(err error) string {
	if e := (*tokens.ExchangeError)(nil); errors.As(err, &e) {
		return e.Code
	}
	if p := (*sso.Problem)(nil); errors.As(err, &p) {
		return p.Code
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

func wantCode(t *testing.T, err error, want string) {
	t.Helper()
	if code(err) != want {
		t.Errorf("got %v, want %s", err, want)
	}
}

func (w *world) audited(t *testing.T, action string) []*domain.AuditEntry {
	t.Helper()
	l, err := w.env.St.ListAudit(t.Context(), audit.Filter{Action: action}, store.Page{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return l.Items
}

// keySet checks signatures as another instance does: with the keys that are published now.
type keySet struct{ w *world }

func (k keySet) VerifySignature(ctx context.Context, raw string) ([]byte, error) {
	sig, err := jose.ParseSignedCompact(raw, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return nil, err
	}
	set, err := k.w.Keys(ctx)
	if err != nil {
		return nil, err
	}
	for _, key := range set.Key(sig.Signatures[0].Protected.KeyID) {
		return sig.Verify(key)
	}
	return nil, errors.New("no such key")
}

func (o *other) verifier() *oidc.IDTokenVerifier {
	return oidc.NewVerifier(base+"/v1/peers/issuer", keySet{o.w}, &oidc.Config{ClientID: o.client, SupportedSigningAlgs: []string{"ES256"}, Now: func() time.Time { return o.w.now }})
}

// TestCodeOnce: a code is for one instance, one browser and one time, and whatever goes wrong uses it up.
func TestCodeOnce(t *testing.T) {
	w := newWorld(t)
	o, third := w.other(t, idThere).joins(t), w.other(t, idThird).joins(t)
	for name, try := range map[string]func(c string) error{
		"another verifier": func(c string) error {
			_, err := o.fetch(c, func(f url.Values) { f.Set("code_verifier", strings.Repeat("x", 43)) })
			return err
		},
		"no verifier": func(c string) error {
			_, err := o.fetch(c, func(f url.Values) { f.Del("code_verifier") })
			return err
		},
		"another address": func(c string) error {
			_, err := o.fetch(c, func(f url.Values) { f.Set("redirect_uri", third.callback()) })
			return err
		},
		"another instance": func(c string) error { _, err := third.fetch(c, nil); return err },
		"after a minute":   func(c string) error { w.now = w.now.Add(time.Minute); _, err := o.fetch(c, nil); return err },
	} {
		c := o.code(t, w.who)
		wantCode(t, try(c), "invalid_grant")
		if a, err := o.fetch(c, nil); err == nil {
			t.Errorf("%s, and then it works: %+v", name, a)
		}
	}
	if len(o.told()) != 0 {
		t.Error("somebody was signed out who never came")
	}
	c := o.code(t, w.who)
	if a, err := o.fetch(c, nil); err != nil || a.IDToken == "" || a.AccessToken == "" {
		t.Fatalf("%+v %v", a, err)
	}
	w.now = w.now.Add(time.Second)
	_, err := o.fetch(c, nil) // somebody else has it too
	wantCode(t, err, "invalid_grant")
	w.work(t)
	if n := len(o.told()); n != 1 {
		t.Errorf("a code used twice signs the person out there: heard %d", n)
	}
	if l := w.audited(t, "peer.signin.code_reused"); len(l) == 0 {
		t.Error("not audited")
	}
	// The other server shows its own secret, once.
	_, err = w.Token(t.Context(), o.client, third.secret, true, url.Values{"grant_type": {"authorization_code"}})
	wantCode(t, err, "invalid_client")
	_, err = o.fetch(c, func(f url.Values) { f.Set("client_secret", o.secret) })
	wantCode(t, err, "invalid_request")
	_, err = o.fetch(c, func(f url.Values) { f.Add("code", "another") })
	wantCode(t, err, "invalid_request")
}

// work runs the jobs that are due, as the runner does.
func (w *world) work(t *testing.T) (errs []error) {
	t.Helper()
	at := w.now
	if real := time.Now(); real.After(at) { // the queue stamps new jobs with the real clock
		at = real
	}
	list, err := w.env.St.ClaimJobs(t.Context(), "test", []string{jobLogout}, 100, at, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range list {
		state, msg, again := domain.JobSucceeded, "", time.Time{}
		if err := w.logout(t.Context(), j); err != nil {
			errs = append(errs, err)
			if state, msg = domain.JobFailed, err.Error(); !strings.Contains(msg, "was not told that") { // the last try
				state, again = domain.JobPending, w.now.Add(time.Minute)
			}
		}
		if err := w.env.St.FinishJob(t.Context(), j.ID, "test", state, again, msg); err != nil {
			t.Fatal(err)
		}
	}
	return errs
}

// TestOfferOnce: a setup code is for one instance, one use and a quarter of an hour, and what an earlier one
// set up goes on until the next one was used.
func TestOfferOnce(t *testing.T) {
	w := newWorld(t)
	o, third := w.other(t, idThere), w.other(t, idThird)
	c := o.offer(t)
	_, err := third.asks(c.ClientID, c.Secret, nil)
	wantCode(t, err, "wrong_instance")
	_, err = third.asks(c.ClientID, c.Secret, func(q *sso.Hello) { q.Instance = idThere }) // it lies about who it is, and people still go only to the card's address
	wantCode(t, err, "callback_changed")
	_, err = o.asks(c.ClientID, "guess", nil)
	wantCode(t, err, "unknown_client")
	if a, err := o.asks(c.ClientID, c.Secret, func(q *sso.Hello) { q.Check = true }); err != nil || a.Secret != "" || a.Proof == "" {
		t.Errorf("only looking: %+v %v", a, err)
	}
	if v, err := w.Look(t.Context()); err != nil || len(v.Clients) != 1 || v.Clients[0].State != "offered" || v.Clients[0].OfferUntil == nil || v.Clients[0].By != "owner" {
		t.Errorf("a code waits: %+v %v", v, err)
	}
	a, err := o.asks(c.ClientID, c.Secret, nil)
	if err != nil {
		t.Fatal(err)
	}
	o.client, o.secret = c.ClientID, a.Secret
	_, err = o.asks(c.ClientID, c.Secret, nil)
	wantCode(t, err, "invalid_client")

	late := third.offer(t)
	w.now = w.now.Add(15 * time.Minute)
	_, err = third.asks(late.ClientID, late.Secret, nil)
	wantCode(t, err, "unknown_client")

	first, next := o.offer(t), o.offer(t)
	if next.ClientID != o.client || first.Secret == next.Secret {
		t.Errorf("%+v %+v", first, next)
	}
	_, err = o.asks(first.ClientID, first.Secret, nil)
	wantCode(t, err, "invalid_client")
	if _, err = o.asks(o.client, o.secret, nil); err != nil {
		t.Errorf("a code that nobody used changed something: %v", err)
	}
	if a, err = o.asks(next.ClientID, next.Secret, nil); err != nil {
		t.Fatal(err)
	}
	_, err = o.asks(o.client, o.secret, nil)
	wantCode(t, err, "invalid_client")
	o.secret = a.Secret
	o.visits(t, w.who)

	// Stopped here: a code that waits is void too.
	void := o.offer(t)
	if err := w.Stop(t.Context(), o.peer.ID, o.peer.Name); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{o.secret, void.Secret} {
		_, err = o.asks(o.client, s, nil)
		wantCode(t, err, "unknown_client")
	}
	wantCode(t, w.Stop(t.Context(), o.peer.ID, o.peer.Name), "no_sign_in")
	wantCode(t, w.Allow(t.Context(), o.peer.ID, true, nil), "no_sign_in")
}

// TestSecretChanges: the other instance asks for a new secret now and then, and both work until it used the
// new one: the answer may have been lost on the way.
func TestSecretChanges(t *testing.T) {
	w := newWorld(t)
	o := w.other(t, idThere).joins(t)
	renew := func(q *sso.Hello) { q.NewSecret = true }
	lost, err := o.asks(o.client, o.secret, renew)
	if err != nil {
		t.Fatal(err)
	}
	next, err := o.asks(o.client, o.secret, renew)
	if err != nil || next.Secret == "" || next.Secret == lost.Secret {
		t.Fatalf("%+v %v", next, err)
	}
	_, err = o.asks(o.client, lost.Secret, nil)
	wantCode(t, err, "invalid_client")
	if _, err = o.asks(o.client, o.secret, nil); err != nil {
		t.Errorf("the old one before the new one was used: %v", err)
	}
	if _, err = o.asks(o.client, next.Secret, nil); err != nil {
		t.Error(err)
	}
	_, err = o.asks(o.client, o.secret, nil)
	wantCode(t, err, "invalid_client")
	o.secret = next.Secret

	state := func() string {
		m, err := w.States(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return m[o.peer.ID]
	}
	if _, err = o.asks(o.client, o.secret, func(q *sso.Hello) { q.Leave = true }); err != nil || state() != "left" {
		t.Errorf("it follows no longer: %v, %s", err, state())
	}
	if _, err = o.asks(o.client, o.secret, nil); err != nil || state() != "on" {
		t.Errorf("and again: %v, %s", err, state())
	}
	w.env.Set(t, inst, "peers.signin.issue", false)
	_, err = o.asks(o.client, o.secret, nil)
	if wantCode(t, err, "issuer_off"); state() != "" {
		t.Errorf("switched off, and yet %s", state())
	}
}

// TestKeyRotation: the next key is published before it signs, the last one until what it signed ran out,
// and one that is changed at once counts for nothing at once.
func TestKeyRotation(t *testing.T) {
	w := newWorld(t)
	o := w.other(t, idThere).joins(t)
	kids := func() (out []string) {
		set, err := w.Keys(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range set.Keys {
			if !k.IsPublic() || k.Algorithm != "ES256" || k.Use != "sig" {
				t.Errorf("published: %+v", k)
			}
			out = append(out, k.KeyID)
		}
		return out
	}
	kid := func(raw string) string {
		sig, err := jose.ParseSignedCompact(raw, []jose.SignatureAlgorithm{jose.ES256})
		if err != nil {
			t.Fatal(err)
		}
		return sig.Signatures[0].Protected.KeyID
	}
	check := func(raw string) error { _, err := o.verifier().Verify(t.Context(), raw); return err }
	in := func(raw string) string { t.Helper(); w.who = w.signsIn(t, w.env.User); return o.visits(t, w.who) }

	began := w.now
	first := in("")
	one := kids()
	if len(one) != 1 || kid(first) != one[0] || check(first) != nil {
		t.Fatalf("%v %v", one, check(first))
	}
	w.now = began.Add(88*24*time.Hour + time.Minute)
	two := kids()
	if len(two) != 2 || !slices.Contains(two, one[0]) {
		t.Fatalf("two days before: %v", two)
	}
	if raw := in(""); kid(raw) != one[0] || check(raw) != nil {
		t.Error("the new one signs before it was announced long enough")
	}
	w.now = began.Add(90*24*time.Hour - time.Second)
	last := in("")
	w.now = w.now.Add(2 * time.Minute)
	next := in("")
	if kid(last) != one[0] || kid(next) == one[0] || check(last) != nil || check(next) != nil {
		t.Errorf("around the change: %v %v", check(last), check(next))
	}
	w.now = w.now.Add(5 * time.Minute)
	if now := kids(); len(now) != 1 || now[0] != kid(next) {
		t.Errorf("after the last answer of the old one ran out: %v", now)
	}

	// Now: a code is on its way, and an answer just arrived.
	w.who = w.signsIn(t, w.env.User)
	code, fresh := o.code(t, w.who), o.visits(t, w.who)
	if err := w.Rotate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if check(fresh) == nil {
		t.Error("the dropped key still counts")
	}
	if a, err := o.fetch(code, nil); err != nil || check(a.IDToken) != nil || kid(a.IDToken) == kid(fresh) {
		t.Errorf("the sign-in under way: %v", err)
	}
	if n := len(w.audited(t, "peer.signin.key_rotated")); n != 2 {
		t.Errorf("%d entries", n)
	}
	// A long stop: the key is overdue, and the next one is still announced first.
	w.now = w.now.Add(400 * 24 * time.Hour)
	raw := in("")
	if l := kids(); len(l) != 2 || kid(raw) != l[0] && kid(raw) != l[1] || check(raw) != nil {
		t.Errorf("%v %v", l, check(raw))
	}
	r, err := w.env.St.GetRecord(t.Context(), kindKey, kid(raw))
	if err != nil || strings.Contains(string(r.Data), `"d"`) {
		t.Errorf("a private key lies open: %v", err)
	}
}

// TestAuthorizeNeedsSession: only the browser of somebody who signed in here gets a code, it goes to the one
// address that is registered, and a question that is not certain sends nobody anywhere.
func TestAuthorizeNeedsSession(t *testing.T) {
	w := newWorld(t)
	o := w.other(t, idThere).joins(t)
	page := func(p *auth.Principal, change func(url.Values), want string) {
		t.Helper()
		a, err := w.Authorize(t.Context(), p, o.question(change))
		if wantCode(t, err, want); a != nil {
			t.Errorf("%s, and it sends them to %+v", want, a)
		}
	}
	page(&auth.Principal{User: w.env.Owner, Token: &domain.Token{}}, nil, "needs_browser") // whatever it may do
	page(&auth.Principal{User: w.env.User, Session: &domain.Session{Provider: domain.SSOMain}}, nil, "follows")
	page(w.who, func(q url.Values) { q.Set("client_id", "kild_other") }, "unknown_client")
	for _, to := range []string{"", "https://evil.test/", o.callback() + "/", o.callback() + "?x=1", strings.Replace(o.callback(), "127.0.0.1", "localhost", 1)} {
		page(w.who, func(q url.Values) { q.Set("redirect_uri", to) }, "wrong_address")
	}
	page(w.who, func(q url.Values) { q.Add("redirect_uri", "https://evil.test/") }, "wrong_address")

	for want, change := range map[string]func(url.Values){
		"unsupported_response_type": func(q url.Values) { q.Set("response_type", "id_token") },
		"invalid_scope":             func(q url.Values) { q.Set("scope", "email") },
		"request_not_supported":     func(q url.Values) { q.Set("request_uri", "https://evil.test/r") },
		"invalid_request":           func(q url.Values) { q.Set("code_challenge_method", "plain") },
		"invalid_request ":          func(q url.Values) { q.Del("code_challenge") },
		"invalid_request  ":         func(q url.Values) { q.Add("state", "twice") },
		"invalid_request   ":        func(q url.Values) { q.Set("max_age", "-1") },
	} {
		if _, q := o.authorize(t, w.who, change); q.Get("error") != strings.TrimSpace(want) || q.Has("code") {
			t.Errorf("want %s: %v", want, q)
		}
	}
	if a, _ := o.authorize(t, nil, nil); !a.SignIn || a.Again {
		t.Errorf("nobody is signed in: %+v", a)
	}
	if _, q := o.authorize(t, nil, func(q url.Values) { q.Set("prompt", "none") }); q.Get("error") != "login_required" {
		t.Errorf("%v", q)
	}
	aged := func(q url.Values) { q.Set("max_age", "3600") }
	if _, q := o.authorize(t, w.who, aged); q.Get("code") == "" {
		t.Errorf("%v", q)
	}
	w.now = w.now.Add(2 * time.Hour)
	if a, _ := o.authorize(t, w.who, aged); !a.SignIn || !a.Again {
		t.Errorf("two hours ago: %+v", a)
	}
	if a, _ := o.authorize(t, w.who, func(q url.Values) { q.Set("prompt", "login") }); !a.SignIn || !a.Again {
		t.Errorf("asked to sign in again: %+v", a)
	}

	// Signed out between the browser's visit and the server's: no answer.
	c := o.code(t, w.who)
	if err := w.env.St.DeleteSession(t.Context(), w.who.Session.ID); err != nil {
		t.Fatal(err)
	}
	_, err := o.fetch(c, nil)
	wantCode(t, err, "invalid_grant")

	// Full: it says so, and is not kept busy by it.
	w.who = w.signsIn(t, w.env.User)
	w.env.Set(t, inst, "peers.signin.code.max_pending", 10)
	for range 12 {
		_, q := o.authorize(t, w.who, nil)
		if e := q.Get("error"); e != "" && e != "temporarily_unavailable" {
			t.Error(q)
		}
	}
	if n := len(w.codes); n > 10 {
		t.Errorf("%d codes wait", n)
	}
	w.now = w.now.Add(time.Minute + time.Second)
	o.visits(t, w.who)
}

// TestNotAllowedThere: who may use it is decided here. Whoever may not reads whom to ask on a page of this
// instance: the other one, which can send any visitor's browser here, learns nobody's name that way.
func TestNotAllowedThere(t *testing.T) {
	w := newWorld(t)
	o := w.other(t, idThere).joins(t)
	only := func(people ...string) {
		t.Helper()
		if err := w.Allow(w.env.Ctx(w.env.Owner), o.peer.ID, len(people) == 0, people); err != nil {
			t.Fatal(err)
		}
	}
	c := o.code(t, w.who)
	only(w.env.Owner.ID)
	_, err := o.fetch(c, nil) // taken off the list on the way
	wantCode(t, err, "invalid_grant")
	a, err := w.Authorize(t.Context(), w.who, o.question(nil))
	is, _ := errors.AsType[*sso.Problem](err)
	if a != nil || is == nil || is.Code != "not_allowed_there" || is.Title != "You may not sign in on "+o.peer.Name+" with your account here" || !strings.Contains(is.Detail, "Ask owner,") {
		t.Errorf("%+v %v", a, err)
	}
	if _, q := o.authorize(t, w.who, func(q url.Values) { q.Set("prompt", "none") }); q.Get("error") != "access_denied" || strings.Contains(q.Encode(), "user") || strings.Contains(q.Encode(), "owner") {
		t.Errorf("without a page: %v", q)
	}
	only(w.env.Owner.ID, w.env.User.ID)
	o.visits(t, w.who)
	only()
	o.visits(t, w.who)
	wantCode(t, w.Allow(t.Context(), o.peer.ID, false, []string{"usr_nobody"}), "no_such_person")
	if n := len(w.audited(t, "peer.signin.people")); n != 3 {
		t.Errorf("%d entries", n)
	}
	v, err := w.Look(t.Context())
	if err != nil || len(v.Clients) != 1 || v.Clients[0].State != "on" || v.Clients[0].SignedIn != 1 || !v.Clients[0].Everyone || v.Clients[0].Until == nil {
		t.Errorf("%+v %v", v, err)
	}
}

// TestLeftOnTheWay: somebody signs out or is disabled after their session was looked at and before the answer
// about them is written down. Whoever ended the session found nobody to tell, so there is no answer.
func TestLeftOnTheWay(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	c, err := find(ctx, w.env.St, byID(w.other(t, idThere).joins(t).client))
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		what  string
		leave func() error
	}{
		{"signed out", func() error { return w.env.St.DeleteSession(ctx, w.who.Session.ID) }},
		{"disabled", func() error {
			u, err := w.env.St.GetUser(ctx, w.env.User.ID)
			if err != nil {
				return err
			}
			u.DisabledAt = &w.now
			return w.env.St.UpdateUser(ctx, u)
		}},
	} {
		w.who = w.signsIn(t, w.env.User)
		if err := x.leave(); err != nil {
			t.Fatal(err)
		}
		if err := w.visited(ctx, c, w.who.Session, w.env.User, "token", "key"); !errors.Is(err, errLeftMeanwhile) {
			t.Errorf("%s: %v", x.what, err)
		}
		if v, err := visitsOf(ctx, w.env.St, ""); err != nil || len(v) != 0 {
			t.Errorf("%s: %+v %v", x.what, v, err)
		}
	}
}

// TestLeftAgainWhileTold: somebody signs out, comes back and signs out once more, all while the other instance
// still answers to the first time. It is told again, without anybody doing something.
func TestLeftAgainWhileTold(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	o := w.other(t, idThere).joins(t)
	leaves := func() {
		if err := w.env.St.Tx(ctx, func(tx store.Tx) error { return w.Gone(ctx, tx, w.env.User.ID) }); err != nil {
			t.Error(err)
		}
	}
	o.visits(t, w.who)
	leaves()
	o.meanwhile(func() { w.now = w.now.Add(time.Second); leaves() })
	if errs := w.work(t); len(errs) != 1 || !errors.Is(errs[0], errLeftAgain) {
		t.Errorf("%v", errs)
	}
	o.meanwhile(nil)
	w.now = w.now.Add(3 * time.Hour)
	if errs := w.work(t); len(errs) != 0 {
		t.Errorf("%v", errs)
	}
	if n := len(o.told()); n != 2 {
		t.Errorf("it heard %d of 2", n)
	}
	if v, err := visitsOf(ctx, w.env.St, ""); err != nil || len(v) != 0 {
		t.Errorf("%+v %v", v, err)
	}
}

// TestLogoutRetried: somebody leaves here while another instance is off. It hears it when it is back, and
// until then an admin reads who may still be signed in there, and until when at most.
func TestLogoutRetried(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	o, never := w.other(t, idThere).joins(t), w.other(t, idThird).joins(t)
	o.visits(t, w.who)
	leaves := func(u *domain.User) {
		t.Helper()
		if err := w.env.St.Tx(ctx, func(tx store.Tx) error { return w.Gone(ctx, tx, u.ID) }); err != nil {
			t.Fatal(err)
		}
	}
	untold := func() []Untold {
		t.Helper()
		v, err := w.Look(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return v.Untold
	}
	o.goes(true)
	leaves(w.env.User)
	if errs := w.work(t); len(errs) != 1 {
		t.Fatalf("%v", errs)
	}
	l := untold()
	if len(l) != 1 || l[0].Name != "user" || l[0].Error == "" || !l[0].Trying || l[0].Instance != o.peer.Name || l[0].Until.Sub(w.now).Round(time.Hour) != 7*24*time.Hour {
		t.Fatalf("%+v", l)
	}
	o.goes(false)
	w.now = w.now.Add(3 * time.Hour)
	if errs := w.work(t); len(errs) != 0 || len(untold()) != 0 {
		t.Errorf("%v %+v", errs, untold())
	}
	heard := o.told()
	if len(heard) != 1 || len(never.told()) != 0 {
		t.Fatalf("heard %d, and %d where they never were", len(heard), len(never.told()))
	}
	tok, err := o.verifier().VerifyLogout(ctx, heard[0]) // go-oidc's own check of OpenID Connect Back-Channel Logout
	if err != nil || tok.Subject != w.env.User.ID || tok.TokenID == "" || tok.Expiry.Sub(tok.IssuedAt) > 2*time.Minute || !tok.IssuedAt.Equal(w.now.Truncate(time.Second)) {
		t.Errorf("%+v %v", tok, err)
	}

	// They come back before the job is due again: it hears it first, and nothing while its server asks.
	o.visits(t, w.who)
	o.goes(true)
	leaves(w.env.User)
	w.work(t)
	o.goes(false)
	c := o.code(t, w.who)
	if n := len(o.told()); n != 2 || len(untold()) != 0 {
		t.Errorf("heard %d, untold %+v", n, untold())
	}
	if _, err := o.fetch(c, nil); err != nil || len(o.told()) != 2 {
		t.Errorf("heard %d, %v", len(o.told()), err)
	}

	// Longer than peers.signin.logout.retry_for, and the account is gone: named as long as a session can live.
	w.env.Set(t, inst, "peers.signin.logout.retry_for", int((24 * time.Hour).Milliseconds()))
	o.goes(true)
	leaves(w.env.User)
	if err := w.env.St.DeleteUser(ctx, w.env.User.ID); err != nil {
		t.Fatal(err)
	}
	w.work(t)
	w.now = w.now.Add(25 * time.Hour)
	if errs := w.work(t); len(errs) != 1 || !strings.Contains(errs[0].Error(), "was not told that user left") {
		t.Errorf("%v", errs)
	}
	if l := untold(); len(l) != 1 || l[0].Trying || l[0].Name != "user" {
		t.Errorf("%+v", l)
	}
	w.now = w.now.Add(7 * 24 * time.Hour)
	w.work(t)
	if v, err := visitsOf(ctx, w.env.St, ""); err != nil || len(v) != 0 {
		t.Errorf("nobody can be signed in there any more, and yet %+v %v", v, err)
	}
}
