package sso_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/peers"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/teams/teamstest"
)

// ---- a main instance that somebody has taken over: it signs whatever the test wants ----

type fakeMain struct {
	t   *testing.T
	srv *httptest.Server
	key *ecdsa.PrivateKey
	kid string
	now func() time.Time

	mu       sync.Mutex
	id, name string
	issuer   string                              // what it calls itself; "": its own address
	refuse   string                              // the code with which it answers every question
	old      bool                                // a version that knows nothing of all this
	claims   func(map[string]any)                // changes what it says about a person
	sign     func(typ string, claims any) string // nil: with its key
	keys     []jose.JSONWebKey                   // what it publishes; nil: its key
	hold     chan struct{}                       // the answer about a person waits for this
	held     chan struct{}                       // and says here that it does
	greeted  func(sso.Hello)                     // runs before it answers this instance's server
	codes    map[string]grant
	reads    int // of the keys
	asked    []sso.Hello
	secrets  int
}

const mainID = "ins_00000000000000000000000001"

func newMain(t *testing.T) *fakeMain {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	m := &fakeMain{t: t, key: key, kid: "k1", now: time.Now, id: mainID, name: "Frankfurt", codes: map[string]grant{}}
	m.serve(t)
	return m
}

func (m *fakeMain) serve(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+sso.IssuerPath+"/register", m.register)
	mux.HandleFunc("GET "+sso.IssuerPath+"/keys", func(w http.ResponseWriter, _ *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.reads++
		keys := m.keys
		if keys == nil {
			keys = []jose.JSONWebKey{{Key: &m.key.PublicKey, KeyID: m.kid, Algorithm: "ES256", Use: "sig"}}
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: keys})
	})
	mux.HandleFunc("POST "+sso.IssuerPath+"/token", m.token)
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		old := m.old
		m.mu.Unlock()
		if old {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":404,"code":"not_found","title":"Not found","detail":"no such route"}`))
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(m.srv.Close)
}

// moved is the same instance, its key included, at another address.
func (m *fakeMain) moved() *fakeMain {
	n := &fakeMain{t: m.t, key: m.key, kid: m.kid, now: m.now, id: m.id, name: m.name, codes: map[string]grant{}}
	n.serve(m.t)
	return n
}

func (m *fakeMain) iss() string {
	if m.issuer != "" {
		return m.issuer
	}
	return m.srv.URL + sso.IssuerPath
}

func signWith(t *testing.T, alg jose.SignatureAlgorithm, key any, kid, typ string, claims any) string {
	t.Helper()
	o := &jose.SignerOptions{}
	if typ != "" {
		o = o.WithType(jose.ContentType(typ))
	}
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: jose.JSONWebKey{Key: key, KeyID: kid}}, o)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(claims)
	obj, err := s.Sign(b)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := obj.CompactSerialize()
	return out
}

func (m *fakeMain) signed(typ string, claims any) string {
	if m.sign != nil {
		return m.sign(typ, claims)
	}
	return signWith(m.t, jose.ES256, m.key, m.kid, typ, claims)
}

func (m *fakeMain) register(w http.ResponseWriter, r *http.Request) {
	var q sso.Hello
	_ = json.NewDecoder(r.Body).Decode(&q)
	m.mu.Lock()
	greeted := m.greeted
	m.mu.Unlock()
	if greeted != nil {
		greeted(q)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.asked = append(m.asked, q)
	w.Header().Set("Content-Type", "application/json")
	if m.refuse != "" {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": m.refuse, "kild_what": "No"})
		return
	}
	a := sso.HelloAnswer{Issuer: m.iss(), Instance: m.id, Name: m.name, Proof: m.signed(sso.ProofType, sso.Proof{Issuer: m.iss(), Audience: q.ClientID, Instance: m.id, Nonce: q.Nonce})}
	if !q.Check && (q.Secret == "setup" || q.NewSecret) {
		m.secrets++
		a.Secret = fmt.Sprint("lasting-", m.secrets)
	}
	_ = json.NewEncoder(w).Encode(a)
}

func (m *fakeMain) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	m.mu.Lock()
	g, found := m.codes[r.PostForm.Get("code")]
	delete(m.codes, r.PostForm.Get("code"))
	hold, held := m.hold, m.held
	m.mu.Unlock()
	if hold != nil {
		held <- struct{}{}
		<-hold
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	w.Header().Set("Content-Type", "application/json")
	if _, _, ok := r.BasicAuth(); !ok || !found || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		return
	}
	now := m.now()
	c := map[string]any{"iss": m.iss(), "aud": "kild_b", "nonce": g.nonce, "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
		"auth_time": now.Add(-time.Minute).Unix(), "amr": []string{"pwd"}, "jti": rand.Text()}
	for k, v := range g.claims {
		c[k] = v
	}
	if m.claims != nil {
		m.claims(c)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "nothing", "token_type": "Bearer", "expires_in": 300, "id_token": m.signed("JWT", c)})
}

// with changes m under its lock.
func (m *fakeMain) with(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn()
}

func (m *fakeMain) code() string {
	return sso.SetupCode{Issuer: m.srv.URL + sso.IssuerPath, ClientID: "kild_b", Secret: "setup"}.String()
}

// ---- the instance that follows it ----

type follower struct {
	*fx
	main      *fakeMain
	connected []string // "<person> <address there> <replaced>"
	told      []string // what admins hear
	ended     int
}

const here = "ins_0000000000000000000000000b"

var inst = config.Ref{Scope: config.ScopeInstance}

func follow(t *testing.T) *follower {
	t.Helper()
	f := alone(t)
	f.use(t, f.main)
	return f
}

// alone has a main instance in reach and uses none.
func alone(t *testing.T) *follower {
	t.Helper()
	t.Parallel()
	f := &follower{fx: &fx{Env: teamstest.New(t), now: time.Now()}, main: newMain(t)}
	p := peers.New(peers.Options{Store: f.St, Config: f.Cfg, Self: func(context.Context) string { return here }, Name: func() string { return "Basel" }})
	p.Loopback = true
	f.svc = sso.New(sso.Options{Store: f.St, Config: f.Cfg, Auth: f.Auth, Authz: f.Authz, Peers: p, Now: func() time.Time { return f.now },
		OnConnected: func(_ context.Context, u *domain.User, there string, replaced bool) {
			f.connected = append(f.connected, fmt.Sprint(u.Email, " ", there, " ", replaced))
		},
		OnMain:  func(_ context.Context, what, name, _ string) { f.told = append(f.told, what+" "+name) },
		OnEnded: func() { f.ended++ }})
	f.Auth.PasswordPolicy = f.svc.PasswordPolicy
	return f
}

func (f *follower) use(t *testing.T, m *fakeMain) *sso.MainPlan {
	t.Helper()
	m.now = func() time.Time { return f.now } // both clocks are right, unless a test says otherwise
	plan, err := f.svc.UseMain(f.Ctx(f.Owner), req, f.P(t, f.Owner), m.code(), false)
	if err != nil {
		t.Fatal(err)
	}
	f.main = m
	return plan
}

var someIP = auth.Meta{IP: "192.0.2.1"}

// start is a browser on its way: where it was sent, and its state.
func (f *follower) start(t *testing.T, who map[string]any) (q url.Values, state string) {
	t.Helper()
	to, state, err := f.svc.StartMain(context.Background(), "/projects")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(to)
	a := u.Query()
	if a.Get("code_challenge_method") != "S256" || a.Get("nonce") == "" || a.Get("max_age") == "" || a.Get("response_type") != "code" || a.Get("redirect_uri") != "https://kild.test/v1/sso/main/callback" {
		t.Fatalf("it asks %v", a)
	}
	code := rand.Text()
	f.main.with(func() {
		f.main.codes[code] = grant{challenge: a.Get("code_challenge"), nonce: a.Get("nonce"), claims: who}
	})
	return url.Values{"code": {code}, "state": {state}, "iss": {f.main.iss()}}, state
}

func never(*domain.User) time.Time { return time.Time{} }

// comes is somebody who signed in on the main instance and arrives here.
func (f *follower) comes(t *testing.T, who map[string]any) (*sso.Result, error) {
	t.Helper()
	q, state := f.start(t, who)
	return f.svc.MainCallback(context.Background(), q, state, never, someIP)
}

func person(sub, email string) map[string]any {
	return map[string]any{"sub": sub, "email": email, "name": "Somebody"}
}

// connects ties sub over there to u here, with u's password, and returns what came of it.
func (f *follower) connects(t *testing.T, sub string, u *domain.User) *sso.Settled {
	t.Helper()
	res, err := f.comes(t, person(sub, u.Email))
	if err != nil || res.Arrival == "" || res.Principal != nil || res.Cookie != "" {
		t.Fatalf("the first time: %+v %v", res, err)
	}
	done, err := f.svc.Settle(context.Background(), nil, res.Arrival, sso.SettleInput{Email: u.Email, Password: teamstest.Password}, someIP)
	if err != nil || done.Session == nil || done.Cookie == "" || done.User.ID != u.ID || done.Redirect != "/projects" {
		t.Fatalf("connecting: %+v %v", done, err)
	}
	return done
}

func (f *follower) sessions(t *testing.T) int {
	t.Helper()
	l, err := f.St.ListSSOSessions(context.Background(), domain.SSOMain)
	if err != nil {
		t.Fatal(err)
	}
	return len(l)
}

func (f *follower) people(t *testing.T) []*domain.SSOIdentity {
	t.Helper()
	l, err := f.St.ListSSOProviderIdentities(context.Background(), domain.SSOMain)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func (f *follower) status(t *testing.T) *sso.MainView {
	t.Helper()
	v, err := f.svc.MainStatus(f.Ctx(f.Owner), f.P(t, f.Owner))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestHostileMain is the first line of the threat table: whoever has the main instance says whatever they
// like, signed with its real key.
func TestHostileMain(t *testing.T) {
	f := follow(t)
	ctx := context.Background()
	f.connects(t, "usr_owner", f.Owner)
	f.connects(t, "usr_user", f.User)
	before := f.sessions(t)

	// As the owner: nobody is signed in before this instance's password was entered.
	res, err := f.comes(t, person("usr_owner", f.Owner.Email))
	if err != nil || res.Principal != nil || res.Cookie != "" || res.Arrival == "" {
		t.Fatalf("the owner's subject opens %+v %v", res, err)
	}
	for _, in := range []sso.SettleInput{{}, {Password: "guess"}, {Email: f.User.Email, Password: teamstest.Password + "x"}, {Create: true, Password: teamstest.Password}} {
		if done, err := f.svc.Settle(ctx, nil, res.Arrival, in, someIP); err == nil {
			t.Errorf("%+v gets in as %s", in, done.User.Email)
		}
	}
	w, err := f.svc.Welcome(ctx, nil, res.Arrival, false)
	if err != nil || w.Kind != sso.ArrivalConfirm || w.Create || w.You != "" {
		t.Errorf("%+v %v", w, err)
	}

	// As somebody nobody knows, with the owner's address, checked, and with every right in the world.
	bad := person("usr_evil", f.Owner.Email)
	for k, v := range map[string]any{"email_verified": true, "groups": []string{"admins", "owners"}, "roles": []string{"owner"}, "role": "owner", "preferred_username": f.Owner.Email} {
		bad[k] = v
	}
	if res, err = f.comes(t, bad); err != nil || res.Principal != nil || res.Arrival == "" {
		t.Fatalf("an address found an account: %+v %v", res, err)
	}
	if n := f.sessions(t); n != before {
		t.Errorf("%d sessions, %d before", n, before)
	}
	if n := len(f.people(t)); n != 2 {
		t.Errorf("%d people are connected", n)
	}

	// As a person who connected: their account and their rights here, whatever it claims.
	bad["sub"] = "usr_user"
	if res, err = f.comes(t, bad); err != nil || res.Principal == nil || res.Principal.User.ID != f.User.ID {
		t.Fatalf("%+v %v", res, err)
	}
	u, _ := f.St.GetUser(ctx, f.User.ID)
	if u.Role != domain.InstanceUser || u.Email != "user@example.com" || res.Principal.IsAdmin() {
		t.Errorf("the main instance changed %+v", u)
	}
	if m, _ := f.St.ListMemberships(ctx, store.MembershipFilter{UserID: u.ID}); len(m) != 1 { // their own workspace
		t.Errorf("it gave them %+v", m)
	}
	if err := f.Auth.Lasting(res.Principal); err != auth.ErrConfirm { //nolint:errorlint // exactly this one
		t.Errorf("the session may make something that lasts: %v", err)
	}

	// Admins can be kept out altogether.
	f.Set(t, inst, "peers.signin.admins", "never")
	if res, err = f.comes(t, person("usr_owner", f.Owner.Email)); err == nil || res.Arrival != "" || res.Principal != nil {
		t.Errorf("never, and yet %+v %v", res, err)
	}
}

// TestNeverMatchedByEmail: the address is the same on both sides and called checked. It still finds nobody.
func TestNeverMatchedByEmail(t *testing.T) {
	f := follow(t)
	f.Set(t, inst, "sso.link_by_email", true) // counts for every other provider
	who := person("usr_new", strings.ToUpper(f.User.Email))
	who["email_verified"] = true
	res, err := f.comes(t, who)
	if err != nil || res.Principal != nil || res.Arrival == "" {
		t.Fatalf("%+v %v", res, err)
	}
	if w, err := f.svc.Welcome(context.Background(), nil, res.Arrival, false); err != nil || w.Kind != sso.ArrivalConnect || w.You != "" {
		t.Errorf("%+v %v", w, err)
	}
	// Not where accounts are made by themselves either: the address is taken, and says whose word it was.
	f.Set(t, inst, "peers.signin.create_accounts", true)
	_, err = f.svc.Settle(context.Background(), nil, res.Arrival, sso.SettleInput{Create: true, Password: teamstest.Password}, someIP)
	wantCode(t, err, "address_taken")
	if len(f.people(t)) != 0 || f.sessions(t) != 0 {
		t.Error("somebody was connected or signed in")
	}
}

// TestConnectNeedsLocalSession: an account is connected with this instance's password or right after a
// sign-in with another provider, never from a session the main instance opened.
func TestConnectNeedsLocalSession(t *testing.T) {
	f := follow(t)
	ctx := context.Background()
	f.connects(t, "usr_user", f.User)
	res, err := f.comes(t, person("usr_user", f.User.Email))
	if err != nil || res.Principal == nil {
		t.Fatalf("%+v %v", res, err)
	}
	evil, err := f.comes(t, person("usr_evil", "evil@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	before := f.P(t, f.User) // signed in here, but not to prove anything now: a cookie is not a yes
	before.Session.CreatedAt = f.now.Add(-time.Hour)
	for name, p := range map[string]*auth.Principal{"the main instance's own": res.Principal, "an old one": before, "none": nil} {
		if w, err := f.svc.Welcome(ctx, p, evil.Arrival, false); err != nil || w.Ready {
			t.Errorf("%s session is ready to connect: %+v %v", name, w, err)
		}
		if _, err := f.svc.Settle(ctx, p, evil.Arrival, sso.SettleInput{}, someIP); code(err) != "prove_first" {
			t.Errorf("%s session connects: %v", name, err)
		}
	}
	if l := f.people(t); len(l) != 1 || l[0].Subject != "usr_user" {
		t.Errorf("%+v", l)
	}
	fresh := f.P(t, f.User)
	fresh.Session.CreatedAt = f.now.Add(time.Second)
	done, err := f.svc.Settle(ctx, fresh, evil.Arrival, sso.SettleInput{}, someIP)
	if err != nil || done.Session != nil || done.User.ID != f.User.ID {
		t.Fatalf("right after signing in here with another provider: %+v %v", done, err)
	}
}

// TestConnectTwice: one account over there for one here. A second one takes its place with the password
// and not otherwise, and the person hears it.
func TestConnectTwice(t *testing.T) {
	f := follow(t)
	ctx := context.Background()
	f.connects(t, "usr_a", f.User)
	f.connects(t, "usr_b", f.User)
	if l := f.people(t); len(l) != 1 || l[0].Subject != "usr_b" {
		t.Errorf("%+v", l)
	}
	if n := f.sessions(t); n != 1 {
		t.Errorf("%d sessions: the first one's ended with its connection", n)
	}
	if len(f.connected) != 2 || f.connected[0] != "user@example.com user@example.com false" || f.connected[1] != "user@example.com user@example.com true" {
		t.Errorf("the person hears %q", f.connected)
	}
	if res, err := f.comes(t, person("usr_a", "a@example.com")); err != nil || res.Principal != nil {
		t.Errorf("the first one still gets in: %+v %v", res, err)
	}
	// Two people here want the same account over there.
	x, _ := f.comes(t, person("usr_c", "c@example.com"))
	y, _ := f.comes(t, person("usr_c", "c@example.com"))
	other := f.NewUser(t, "other@example.com", domain.InstanceUser)
	if _, err := f.svc.Settle(ctx, nil, x.Arrival, sso.SettleInput{Email: other.Email, Password: teamstest.Password}, someIP); err != nil {
		t.Fatal(err)
	}
	_, err := f.svc.Settle(ctx, nil, y.Arrival, sso.SettleInput{Email: f.User.Email, Password: teamstest.Password}, someIP)
	wantCode(t, err, "identity_taken")
}

// TestNoRightsFromMain: demoted here, still the owner there.
func TestNoRightsFromMain(t *testing.T) {
	f := follow(t)
	ctx := context.Background()
	boss := f.NewUser(t, "boss@example.com", domain.InstanceAdmin)
	if res := f.connects(t, "usr_boss", boss); res.User.Role != domain.InstanceAdmin {
		t.Fatalf("%+v", res.User)
	}
	boss.Role = domain.InstanceUser
	if err := f.St.UpdateUser(ctx, boss); err != nil {
		t.Fatal(err)
	}
	who := person("usr_boss", boss.Email)
	who["role"], who["groups"], who["roles"] = "owner", []string{"owners"}, []string{"admin"}
	res, err := f.comes(t, who)
	if err != nil || res.Principal == nil || res.Principal.IsAdmin() {
		t.Fatalf("%+v %v", res, err)
	}
	if u, _ := f.St.GetUser(ctx, boss.ID); u.Role != domain.InstanceUser {
		t.Errorf("signing in made them %s", u.Role)
	}
}

// TestMainProviderIsSpecial: the ordinary way to set up a provider does not reach it.
func TestMainProviderIsSpecial(t *testing.T) {
	f := follow(t)
	ctx, owner := f.Ctx(f.Owner), f.P(t, f.Owner)
	in := sso.ProviderInput{Kind: domain.SSOOIDC, Name: "Mine", Issuer: f.main.iss(), ClientID: "kild_b", ClientSecret: "x", Enabled: true, AutoCreate: true,
		Mappings: []domain.GroupMapping{{Group: "all", Scope: "instance", Role: "admin"}}}
	_, err := f.svc.UpdateProvider(ctx, owner, domain.SSOMain, in)
	wantCode(t, err, "main_provider")
	wantCode(t, f.svc.DeleteProvider(ctx, owner, domain.SSOMain), "main_provider")
	_, _, err = f.svc.Start(ctx, req, domain.SSOMain, "/", f.User.ID) // connecting with a link
	wantCode(t, err, "main_provider")
	if l, err := f.svc.Providers(ctx, owner); err != nil || len(l) != 0 {
		t.Errorf("among the ordinary ones: %+v %v", l, err)
	}
	if l, err := f.svc.Public(ctx); err != nil || len(l) != 0 {
		t.Errorf("among the ordinary buttons: %+v %v", l, err)
	}
	pv, _ := f.St.GetSSOProvider(ctx, domain.SSOMain)
	if pv.Name != "Frankfurt" || pv.AutoCreate || len(pv.Mappings) != 0 {
		t.Errorf("%+v", pv)
	}
	// A Kild from before all this, put back on this database, takes it for an ordinary one that is on.
	if _, err := f.St.Sealer().Open(ctx, f.St, "sso/main/client_secret", pv.ClientSecret); err == nil {
		t.Error("it could sign people in with it, by their addresses")
	}
}

// TestMainIsNotSSOOnly: a machine that may be off is never the only door.
func TestMainIsNotSSOOnly(t *testing.T) {
	f := follow(t)
	f.idp = newIDP(t)
	ctx, owner := f.Ctx(f.Owner), f.P(t, f.Owner)
	in := f.connects(t, "usr_owner", f.Owner)
	_, err := f.svc.SetSSOOnly(ctx, &auth.Principal{User: in.User, Session: in.Session}, true)
	wantCode(t, err, "sso_session_required")
	if f.svc.SessionSSO(ctx, in.Session.ID) {
		t.Error("the page would offer it")
	}
	// On with another provider: that one cannot go, though the main instance is there.
	pv := f.provider(t, nil)
	if err := f.St.PutSSOPolicy(ctx, &domain.SSOPolicy{SSOOnly: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteProvider(ctx, owner, pv.ID); err == nil {
		t.Error("the main instance counted as the one that is left")
	}
}

// TestAnswerAfterCutOff: a hostile main instance keeps its answer about somebody until it has been cut
// off, switched off or replaced. Every one of these also ends the arrivals that wait.
func TestAnswerAfterCutOff(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*testing.T, *follower){
		"cut off on the host": func(t *testing.T, f *follower) { // another process: this one learns it from the database
			if _, err := sso.CutOffMain(context.Background(), f.St, f.Cfg, nil, time.Now()); err != nil {
				t.Error(err)
			}
		},
		"cut off": func(t *testing.T, f *follower) {
			if _, err := f.svc.CutOff(f.Ctx(f.Owner), f.P(t, f.Owner)); err != nil {
				t.Error(err)
			}
		},
		"switched off": func(t *testing.T, f *follower) {
			if _, err := f.svc.MainOff(f.Ctx(f.Owner), f.P(t, f.Owner)); err != nil {
				t.Error(err)
			}
		},
		"off and on again": func(t *testing.T, f *follower) {
			if _, err := f.svc.MainOff(f.Ctx(f.Owner), f.P(t, f.Owner)); err != nil {
				t.Error(err)
			}
			if err := f.svc.MainOn(f.Ctx(f.Owner), f.P(t, f.Owner)); err != nil {
				t.Error(err)
			}
		},
		"another one": func(t *testing.T, f *follower) { f.use(t, newMain(t)) },
	} {
		t.Run(name, func(t *testing.T) {
			f := follow(t)
			ctx, m := context.Background(), f.main
			f.connects(t, "usr_user", f.User)
			waiting, err := f.comes(t, person("usr_new", "new@example.com"))
			if err != nil {
				t.Fatal(err)
			}
			q, state := f.start(t, person("usr_user", f.User.Email))
			m.with(func() { m.hold, m.held = make(chan struct{}), make(chan struct{}, 1) })
			got := make(chan error, 1)
			go func() {
				_, err := f.svc.MainCallback(ctx, q, state, never, someIP)
				got <- err
			}()
			<-m.held
			end(t, f)
			close(m.hold)
			wantCode(t, <-got, "main_gone")
			if n := f.sessions(t); n != 0 {
				t.Errorf("%d sessions", n)
			}
			_, err = f.svc.Settle(ctx, nil, waiting.Arrival, sso.SettleInput{Email: f.User.Email, Password: teamstest.Password}, someIP)
			if c := code(err); c != "main_gone" && c != "arrival_gone" {
				t.Errorf("who waited gets %v", err)
			}
		})
	}
}

// TestSetupAfterCutOff: a hostile main instance keeps its answer to an admin who sets it up, or switches it
// on again, until somebody has cut it off or chosen another one here. The answer changes nothing any more.
func TestSetupAfterCutOff(t *testing.T) {
	t.Parallel()
	enter := func(f *follower, m *fakeMain) func() error {
		return func() error {
			_, err := f.svc.UseMain(f.Ctx(f.Owner), req, &auth.Principal{User: f.Owner}, m.code(), false)
			return err
		}
	}
	on := func(f *follower, _ *fakeMain) func() error {
		return func() error { return f.svc.MainOn(f.Ctx(f.Owner), &auth.Principal{User: f.Owner}) }
	}
	cut := func(t *testing.T, f *follower) {
		if _, err := sso.CutOffMain(context.Background(), f.St, f.Cfg, nil, time.Now()); err != nil {
			t.Error(err)
		}
	}
	other := func(t *testing.T, f *follower) {
		m := newMain(t)
		m.id, m.name = "ins_00000000000000000000000002", "Zurich"
		f.use(t, m)
	}
	for name, x := range map[string]struct {
		before string // "": none, on, off
		waits  func(*follower, *fakeMain) func() error
		then   func(*testing.T, *follower)
		state  string
	}{
		"a new code, cut off":             {"on", enter, cut, "cut_off"},
		"switched on, cut off":            {"off", on, cut, "cut_off"},
		"a new code, another one":         {"on", enter, other, "on"},
		"the first one ever, another one": {"", enter, other, "on"},
	} {
		t.Run(name, func(t *testing.T) {
			f := alone(t)
			m := f.main
			if x.before != "" {
				f.use(t, m)
				f.connects(t, "usr_user", f.User)
			}
			if x.before == "off" {
				if _, err := f.svc.MainOff(f.Ctx(f.Owner), f.P(t, f.Owner)); err != nil {
					t.Fatal(err)
				}
			}
			held, hold := make(chan struct{}, 1), make(chan struct{})
			m.with(func() { m.greeted = func(sso.Hello) { held <- struct{}{}; <-hold } })
			got := make(chan error, 1)
			go func() { got <- x.waits(f, m)() }()
			<-held
			x.then(t, f)
			before := f.status(t)
			close(hold)
			err := <-got
			wantCode(t, err, "main_changed")
			if !strings.Contains(err.Error(), "nothing was saved") || strings.Contains(err.Error(), "a new setup code") != (x.before != "off") {
				t.Errorf("the admin reads %v", err)
			}
			if v := f.status(t); v.State != x.state || v.InstanceID != before.InstanceID || v.URL != before.URL {
				t.Errorf("before the answer %+v, after it %+v", before, v)
			}
			if x.state == "cut_off" {
				_, _, err := f.svc.StartMain(context.Background(), "/")
				wantCode(t, err, "no_main")
			}
		})
	}
}

// TestEndedOnTheWay: signing out everywhere on the main instance, and cutting it off, also count for whoever
// is in the middle of coming in: between its answer and the session, and while their password is checked.
func TestEndedOnTheWay(t *testing.T) {
	f := follow(t)
	ctx, m := context.Background(), f.main
	f.connects(t, "usr_user", f.User)
	leaves := func(sub string) {
		if err := f.svc.MainLogout(ctx, m.signed(sso.LogoutType, logoutClaims(m, sub))); err != nil {
			t.Error(err)
		}
	}
	for i, sub := range []string{"usr_user", "usr_new", "usr_user", "usr_new"} { // for a session, and for an arrival
		q, state := f.start(t, person(sub, "x@example.com"))
		m.with(func() {
			m.hold, m.held = make(chan struct{}), make(chan struct{}, 1)
			m.claims = func(c map[string]any) { c["iat"] = c["iat"].(int64) - int64(2*(i/2)) } // in the same second, or signed first and slower
		})
		got := make(chan error, 1)
		go func() {
			_, err := f.svc.MainCallback(ctx, q, state, never, someIP)
			got <- err
		}()
		<-m.held
		f.now = f.now.Add(time.Millisecond)
		leaves(sub)
		close(m.hold)
		wantCode(t, <-got, "main_signed_out")
	}
	m.with(func() { m.hold = nil })
	settling := func(sub string, end func()) error {
		res, err := f.comes(t, person(sub, "x@example.com"))
		if err != nil {
			t.Fatal(err)
		}
		f.Auth.PasswordPolicy = func(context.Context, *domain.User) error { end(); return nil }
		defer func() { f.Auth.PasswordPolicy = f.svc.PasswordPolicy }()
		_, err = f.svc.Settle(ctx, nil, res.Arrival, sso.SettleInput{Email: f.User.Email, Password: teamstest.Password}, someIP)
		return err
	}
	wantCode(t, settling("usr_other", func() { leaves("usr_other") }), "main_signed_out")
	if n, l := f.sessions(t), f.people(t); n != 0 || len(l) != 1 || l[0].Subject != "usr_user" {
		t.Errorf("%d sessions, connected: %+v", n, l)
	}
	m.with(func() { m.claims = nil })
	if res, err := f.comes(t, person("usr_user", f.User.Email)); err != nil || res.Principal == nil {
		t.Errorf("who signs in there again is welcome: %+v %v", res, err)
	}
	wantCode(t, settling("usr_third", func() {
		if _, err := sso.CutOffMain(ctx, f.St, f.Cfg, nil, f.now); err != nil {
			t.Error(err)
		}
	}), "main_gone")
	if n := f.sessions(t); n != 0 {
		t.Errorf("%d sessions after the cut-off", n)
	}
}

// TestMainChanged: a subject means something only at its issuer, so with another main instance nobody of
// the first one is anybody here, and what the first one signs is worth nothing.
func TestMainChanged(t *testing.T) {
	f := follow(t)
	ctx := context.Background()
	f.connects(t, "usr_user", f.User)
	first := f.main
	q, state := f.start(t, person("usr_user", f.User.Email))
	second := newMain(t)
	second.id, second.name = "ins_00000000000000000000000002", "Zurich"
	if plan, err := f.svc.UseMain(f.Ctx(f.Owner), req, f.P(t, f.Owner), second.code(), true); err != nil || plan.Moved || plan.Stay != 0 || plan.Again != 1 || plan.Name != "Zurich" {
		t.Errorf("said before: %+v %v", plan, err)
	}
	if n := len(f.people(t)); n != 1 {
		t.Fatalf("looking changed something: %d people", n)
	}
	left := make(chan sso.Hello, 2)
	first.with(func() {
		first.greeted = func(q sso.Hello) {
			if q.Leave {
				left <- q
			}
		}
	})
	f.use(t, second)
	select {
	case h := <-left:
		if h.Secret != "lasting-1" || h.Callback != "https://kild.test/v1/sso/main/callback" {
			t.Errorf("%+v", h)
		}
	case <-time.After(20 * time.Second):
		t.Error("the first one never hears that people do not sign in here through it any more")
	}
	if len(f.people(t)) != 0 || f.sessions(t) != 0 {
		t.Error("connections or sessions of the first one are left")
	}
	_, err := f.svc.MainCallback(ctx, q, state, never, someIP)
	if c := code(err); c != "main_gone" && c != "sso_state_mismatch" {
		t.Errorf("a sign-in from before: %v", err)
	}
	if res, err := f.comes(t, person("usr_user", f.User.Email)); err != nil || res.Principal != nil {
		t.Errorf("the same id at another issuer is somebody: %+v %v", res, err)
	}
	second.with(func() {
		second.sign = func(typ string, c any) string { return signWith(t, jose.ES256, first.key, first.kid, typ, c) }
	})
	_, err = f.comes(t, person("usr_user", f.User.Email))
	wantCode(t, err, "sso_bad_id_token")
	if u, _ := f.St.GetUser(ctx, f.User.ID); u.Role != f.User.Role || u.PasswordHash == "" {
		t.Errorf("accounts stay as they are: %+v", u)
	}
}

// TestCutOffFromHost: on the server itself, with the main instance gone and nobody signed in.
func TestCutOffFromHost(t *testing.T) {
	f := follow(t)
	ctx := context.Background()
	f.connects(t, "usr_user", f.User)
	f.main.srv.Close()
	end, err := sso.CutOffMain(ctx, f.St, f.Cfg, nil, time.Now())
	if err != nil || end.Why != "cut_off" || end.Sessions != 1 || end.By != "" {
		t.Fatalf("%+v %v", end, err)
	}
	if v := f.status(t); v.State != "cut_off" || v.Sessions != 0 || v.Name != "Frankfurt" || v.End == nil {
		t.Errorf("%+v", v)
	}
	if !audited(t, f.fx, "peer.signin.cut_off") {
		t.Error("not audited")
	}
	// It was another process, so the one that serves people hears of it from the queue.
	told, ended := len(f.told), f.ended
	left, err := f.St.ClaimJobs(ctx, "test", []string{sso.JobCutOff}, 5, time.Now().Add(time.Second), time.Minute)
	if err != nil || len(left) != 1 {
		t.Fatalf("%+v %v", left, err)
	}
	if err := f.svc.HeardCutOff(ctx, left[0]); err != nil || f.ended != ended+1 || len(f.told) != told+1 || f.told[told] != "cut_off Frankfurt" {
		t.Errorf("%v: open connections were ended %d times, admins heard %q", err, f.ended-ended, f.told[told:])
	}
	_, _, err = f.svc.StartMain(ctx, "/")
	wantCode(t, err, "no_main")
	wantCode(t, f.svc.MainOn(f.Ctx(f.Owner), f.P(t, f.Owner)), "needs_setup_code")
	if at, err := sso.MainCutAt(ctx, f.St); err != nil || at.IsZero() {
		t.Errorf("%v %v", at, err)
	}
	if d, err := f.svc.MainDoor(ctx, true); err != nil || d.Name != "" {
		t.Errorf("the sign-in page still offers %+v %v", d, err)
	}
	// Used again it is a stranger: everybody connects once more, though it has the same key.
	m := f.main.moved()
	if plan := f.use(t, m); plan.Again != 1 || plan.Moved {
		t.Errorf("%+v", plan)
	}
	if len(f.people(t)) != 0 {
		t.Error("the old connections count again")
	}
	if at, err := sso.MainCutAt(ctx, f.St); err != nil || at.IsZero() { // tokens from before stay void
		t.Errorf("%v %v", at, err)
	}
}

func logoutClaims(m *fakeMain, sub string) map[string]any {
	now := m.now()
	return map[string]any{"iss": m.iss(), "aud": "kild_b", "sub": sub, "iat": now.Unix(), "exp": now.Add(2 * time.Minute).Unix(), "jti": rand.Text(),
		"events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}}
}

// TestLogoutTokenRefused: only a token made for this ends a session, and it does so once.
func TestLogoutTokenRefused(t *testing.T) {
	f := follow(t)
	ctx, m := context.Background(), f.main
	f.connects(t, "usr_user", f.User)
	hour := time.Hour
	for name, change := range map[string]func(map[string]any) (typ string){
		"old": func(c map[string]any) string {
			c["iat"], c["exp"] = time.Now().Add(-hour).Unix(), time.Now().Add(-hour+time.Minute).Unix()
			return sso.LogoutType
		},
		"from the future": func(c map[string]any) string {
			c["iat"], c["exp"] = time.Now().Add(hour).Unix(), time.Now().Add(hour+time.Minute).Unix()
			return sso.LogoutType
		},
		"with a nonce":     func(c map[string]any) string { c["nonce"] = "x"; return sso.LogoutType },
		"for another one":  func(c map[string]any) string { c["aud"] = "kild_c"; return sso.LogoutType },
		"for two":          func(c map[string]any) string { c["aud"] = []string{"kild_b", "kild_c"}; return sso.LogoutType },
		"from another one": func(c map[string]any) string { c["iss"] = "https://evil.test" + sso.IssuerPath; return sso.LogoutType },
		"about nobody":     func(c map[string]any) string { delete(c, "sub"); return sso.LogoutType },
		"too long a life":  func(c map[string]any) string { c["exp"] = time.Now().Add(hour).Unix(); return sso.LogoutType },
		"without an id":    func(c map[string]any) string { delete(c, "jti"); return sso.LogoutType },
		"an ID token":      func(c map[string]any) string { delete(c, "events"); return "JWT" },
		"typed otherwise":  func(map[string]any) string { return "JWT" },
	} {
		c := logoutClaims(m, "usr_user")
		typ := change(c)
		if err := f.svc.MainLogout(ctx, m.signed(typ, c)); code(err) != "invalid_request" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := f.sessions(t); n != 1 {
		t.Fatalf("%d sessions after messages that do not count", n)
	}
	if err := f.svc.MainLogout(ctx, m.signed(sso.LogoutType, logoutClaims(m, "usr_nobody"))); err != nil {
		t.Errorf("about somebody who never came here: %v", err)
	}
	// While somebody is on their way: the arrival goes too.
	waiting, err := f.comes(t, person("usr_new", "new@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.MainLogout(ctx, m.signed(sso.LogoutType, logoutClaims(m, "usr_new"))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Welcome(ctx, nil, waiting.Arrival, false); code(err) != "arrival_gone" {
		t.Errorf("%v", err)
	}
	ended := f.ended
	raw := m.signed(sso.LogoutType, logoutClaims(m, "usr_user"))
	if err := f.svc.MainLogout(ctx, raw); err != nil {
		t.Fatal(err)
	}
	if n := f.sessions(t); n != 0 || f.ended == ended {
		t.Errorf("%d sessions are left, told: %v", n, f.ended != ended)
	}
	wantCode(t, f.svc.MainLogout(ctx, raw), "invalid_request") // twice
	if len(f.people(t)) != 1 {
		t.Error("signing out took the connection")
	}
}

// TestUnknownKeyFlood: made-up key names do not make this server ask the main one each time.
func TestUnknownKeyFlood(t *testing.T) {
	f := follow(t)
	m := f.main
	evil := newMain(t)
	m.with(func() { m.reads = 0 })
	for i := range 1000 {
		if err := f.svc.MainLogout(context.Background(), signWith(t, jose.ES256, evil.key, fmt.Sprint("made-up-", i), sso.LogoutType, logoutClaims(m, "usr_user"))); err == nil {
			t.Fatal("a stranger signs people out")
		}
	}
	m.with(func() {
		if m.reads > 1 {
			t.Errorf("the main instance was asked for its keys %d times", m.reads)
		}
		m.kid = "k2" // it changed its key meanwhile
	})
	f.now = f.now.Add(time.Minute)
	if err := f.svc.MainLogout(context.Background(), m.signed(sso.LogoutType, logoutClaims(m, "usr_user"))); err != nil {
		t.Errorf("after the pause: %v", err)
	}
}

// TestTokenAlgorithm: ES256 with a published key, and nothing else, whatever the token says of itself.
func TestTokenAlgorithm(t *testing.T) {
	f := follow(t)
	m := f.main
	f.connects(t, "usr_user", f.User)
	pub, err := x509.MarshalPKIXPublicKey(&m.key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	evil := newMain(t)
	b64 := base64.RawURLEncoding.EncodeToString
	for name, sign := range map[string]func(string, any) string{
		"none": func(typ string, c any) string {
			b, _ := json.Marshal(c)
			return b64([]byte(`{"alg":"none","kid":"k1","typ":"JWT"}`)) + "." + b64(b) + "."
		},
		"HS256 with the public key": func(typ string, c any) string { return signWith(t, jose.HS256, pub, "k1", typ, c) },
		"another key":               func(typ string, c any) string { return signWith(t, jose.ES256, evil.key, "k1", typ, c) },
		"no signature": func(typ string, c any) string {
			raw := signWith(t, jose.ES256, m.key, "k1", typ, c)
			return raw[:strings.LastIndex(raw, ".")+1]
		},
		"a logout token": func(_ string, c any) string { return signWith(t, jose.ES256, m.key, "k1", sso.LogoutType, c) },
		"a proof":        func(_ string, c any) string { return signWith(t, jose.ES256, m.key, "k1", sso.ProofType, c) },
	} {
		m.with(func() { m.sign = sign })
		if _, err := f.comes(t, person("usr_user", f.User.Email)); code(err) != "sso_bad_id_token" {
			t.Errorf("%s: %v", name, err)
		}
	}
	m.with(func() { m.sign = nil })
	if res, err := f.comes(t, person("usr_user", f.User.Email)); err != nil || res.Principal == nil {
		t.Errorf("the real one: %v", err)
	}
}

// TestClaimsAboutSignIn: what the main instance says about how somebody signed in over there is written
// down. Only when they did is judged, and here.
func TestClaimsAboutSignIn(t *testing.T) {
	f := follow(t)
	m := f.main
	f.connects(t, "usr_user", f.User)
	f.connects(t, "usr_owner", f.Owner)
	say := func(k string, v any) {
		m.with(func() {
			m.claims = func(c map[string]any) {
				if c[k] = v; v == nil {
					delete(c, k)
				}
			}
		})
	}
	for _, v := range []any{nil, []string{"mfa", "hwk"}} {
		say("amr", v)
		if res, err := f.comes(t, person("usr_user", f.User.Email)); err != nil || res.Principal == nil {
			t.Errorf("amr %v: %v", v, err)
		}
		if res, err := f.comes(t, person("usr_owner", f.Owner.Email)); err != nil || res.Principal != nil {
			t.Errorf("amr %v lets an admin in without this instance's password: %v", v, err)
		}
	}
	for name, at := range map[string]any{"13 hours ago": time.Now().Add(-13 * time.Hour).Unix(), "missing": nil, "in an hour": time.Now().Add(time.Hour).Unix(), "zero": 0} {
		say("auth_time", at)
		if _, err := f.comes(t, person("usr_user", f.User.Email)); code(err) != "sso_signed_in_too_long_ago" {
			t.Errorf("auth_time %s: %v", name, err)
		}
	}
	for k, v := range map[string]any{"nonce": "of another sign-in", "aud": "kild_c", "iss": "https://evil.test", "sub": "", "exp": time.Now().Add(-time.Hour).Unix()} {
		say(k, v)
		if res, err := f.comes(t, person("usr_user", f.User.Email)); err == nil {
			t.Errorf("%s %v: %+v", k, v, res)
		}
	}
}

// TestClockSkew: half a minute is normal. An hour stops it, and the message says where to look.
func TestClockSkew(t *testing.T) {
	f := follow(t)
	f.connects(t, "usr_user", f.User)
	wrong := func(d time.Duration) error {
		f.main.with(func() {
			f.main.claims = func(c map[string]any) {
				for _, k := range []string{"iat", "exp", "auth_time"} {
					c[k] = c[k].(int64) + int64(d/time.Second)
				}
			}
		})
		_, err := f.comes(t, person("usr_user", f.User.Email))
		return err
	}
	for _, d := range []time.Duration{30 * time.Second, -30 * time.Second} {
		if err := wrong(d); err != nil {
			t.Errorf("%s: %v", d, err)
		}
	}
	for _, d := range []time.Duration{time.Hour, -time.Hour} {
		if err := wrong(d); code(err) != "clocks_differ" || !strings.Contains(err.Error(), "timedatectl") || !strings.Contains(err.Error(), "On Frankfurt it is ") {
			t.Errorf("%s: %v", d, err)
		}
	}
}

// TestMainMoved: its address is part of who it is. At a new one it is the same only with a key this
// instance has seen.
func TestMainMoved(t *testing.T) {
	f := follow(t)
	ctx, owner := f.Ctx(f.Owner), f.P(t, f.Owner)
	f.connects(t, "usr_user", f.User)
	there := f.main.moved()
	f.main.with(func() { f.main.issuer = there.iss() }) // the old address leads to it too, for now
	f.now = f.now.Add(time.Minute)
	_, _, err := f.svc.StartMain(ctx, "/")
	wantCode(t, err, "main_moved")
	if v := f.status(t); !strings.Contains(v.Detail, "everybody stays connected") {
		t.Errorf("with the key known here: %s", v.Detail)
	}
	evil := newMain(t)
	f.main.with(func() { f.main.key, evil.key = evil.key, f.main.key }) // somebody answers there who has not that key
	f.now = f.now.Add(time.Minute)
	if v := f.status(t); v.State != "problem" || !strings.Contains(v.Detail, "Nothing proves that it is still the same one") {
		t.Errorf("with another key: %+v", v)
	}
	f.main.with(func() { f.main.key = evil.key })
	f.now = f.now.Add(time.Minute)
	if v := f.status(t); v.State != "problem" || !strings.Contains(v.Title, "Frankfurt now calls itself "+there.srv.URL) || v.Connected != 1 {
		t.Errorf("%+v", v)
	}
	if plan, err := f.svc.UseMain(ctx, req, owner, there.code(), true); err != nil || !plan.Moved || plan.Stay != 1 || plan.Again != 0 {
		t.Errorf("%+v %v", plan, err)
	}
	f.main.srv.Close() // the old address is gone: the key that is known here has to do
	if plan := f.use(t, there); !plan.Moved || plan.Stay != 1 {
		t.Errorf("%+v", plan)
	}
	if res, err := f.comes(t, person("usr_user", f.User.Email)); err != nil || res.Principal == nil {
		t.Errorf("connected at the old address: %+v %v", res, err)
	}
	stranger := newMain(t) // says it is the same instance, and has another key
	if plan := f.use(t, stranger); plan.Moved || plan.Stay != 0 || plan.Again != 1 {
		t.Errorf("%+v", plan)
	}
	if len(f.people(t)) != 0 {
		t.Error("a stranger got the connections")
	}
}

// TestMainRestored: the main instance comes back from a backup. When it does not know this one any more,
// that stays so here until an admin of this one says otherwise.
func TestMainRestored(t *testing.T) {
	f := follow(t)
	ctx, m := context.Background(), f.main
	f.connects(t, "usr_user", f.User)
	answers := func(refuse string) {
		m.with(func() { m.refuse = refuse })
		f.now = f.now.Add(time.Minute)
	}
	answers("invalid_client") // the setup is older than the last change of the secret
	if v := f.status(t); v.State != "problem" || v.Title == "" || v.Detail == "" || f.sessions(t) != 1 {
		t.Errorf("%+v", v)
	}
	answers("unknown_client")
	if _, _, err := f.svc.StartMain(ctx, "/"); err == nil {
		t.Error("it starts anyway")
	}
	if v := f.status(t); v.State != "ended" || v.Connected != 1 || v.Sessions != 1 {
		t.Errorf("%+v", v)
	}
	if n := len(f.told); n == 0 || f.told[n-1] != "ended Frankfurt" {
		t.Errorf("admins hear %q", f.told)
	}
	if name, yes, err := sso.Follows(ctx, f.St); err != nil || yes || name != "Frankfurt" {
		t.Errorf("it could not be a main instance itself: %q %v %v", name, yes, err)
	}
	answers("") // and restored once more, to one in which it still did
	_, _, err := f.svc.StartMain(ctx, "/")
	wantCode(t, err, "no_main")
	if err := f.svc.MainOn(f.Ctx(f.Owner), f.P(t, f.Owner)); err != nil {
		t.Fatal(err)
	}
	if _, yes, err := sso.Follows(ctx, f.St); err != nil || !yes {
		t.Errorf("on again: %v %v", yes, err)
	}
	if res, err := f.comes(t, person("usr_user", f.User.Email)); err != nil || res.Principal == nil {
		t.Errorf("%+v %v", res, err)
	}
}

// TestOldMainKey: the main instance changed its key because somebody else has the old one. That one runs a
// Kild with it at another address, and is a stranger, also for an admin who enters its setup code: this instance
// has heard of the new key, by asking or from a sign-in, or asks for it then.
func TestOldMainKey(t *testing.T) {
	t.Parallel()
	for name, hears := range map[string]func(*testing.T, *follower){
		"nothing yet": func(*testing.T, *follower) {},
		"asking it": func(t *testing.T, f *follower) {
			f.now = f.now.Add(time.Minute)
			if v := f.status(t); v.State != "on" {
				t.Errorf("%+v", v)
			}
		},
		"a sign-in": func(t *testing.T, f *follower) {
			if res, err := f.comes(t, person("usr_user", f.User.Email)); err != nil || res.Principal == nil {
				t.Errorf("%+v %v", res, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := follow(t)
			f.connects(t, "usr_user", f.User)
			thief := f.main.moved()
			f.main.with(func() { f.main.key, f.main.kid = newMain(t).key, "k2" })
			hears(t, f)
			plan, err := f.svc.UseMain(f.Ctx(f.Owner), req, f.P(t, f.Owner), thief.code(), true)
			if err != nil || plan.Moved || plan.Stay != 0 || plan.Again != 1 {
				t.Errorf("whoever has the old key is told apart: %+v %v", plan, err)
			}
			if plan, err = f.svc.UseMain(f.Ctx(f.Owner), req, f.P(t, f.Owner), f.main.moved().code(), true); err != nil || !plan.Moved || plan.Stay != 1 {
				t.Errorf("whoever has the new one: %+v %v", plan, err)
			}
			if _, err := sso.CutOffMain(f.Ctx(f.Owner), f.St, f.Cfg, nil, f.now); err != nil {
				t.Fatal(err)
			}
			if plan, err = f.svc.UseMain(f.Ctx(f.Owner), req, f.P(t, f.Owner), f.main.moved().code(), true); err != nil || plan.Moved || plan.Stay != 0 {
				t.Errorf("cut off, it is a stranger whatever it says of itself: %+v %v", plan, err)
			}
		})
	}
}

// TestCreatedAccountHasPassword: with peers.signin.create_accounts somebody new gets an account with
// nothing in it, and chooses a password for this instance first: it works when the main one is off.
func TestCreatedAccountHasPassword(t *testing.T) {
	f := follow(t)
	f.idp = newIDP(t)
	ctx := context.Background()
	res, err := f.comes(t, person("usr_new", "new@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	settle := func(pw string) (*sso.Settled, error) {
		return f.svc.Settle(ctx, nil, res.Arrival, sso.SettleInput{Create: true, Password: pw}, someIP)
	}
	_, err = settle(teamstest.Password)
	wantCode(t, err, "sso_no_account")
	f.Set(t, inst, "peers.signin.create_accounts", true)
	for _, pw := range []string{"", "short"} {
		if done, err := settle(pw); err == nil {
			t.Errorf("password %q: %+v", pw, done)
		}
	}
	if _, err := f.St.GetUserByEmail(ctx, "new@example.com"); err == nil || f.sessions(t) != 0 {
		t.Error("an account or a session before there was a password")
	}
	done, err := settle("their own words here")
	if err != nil || done.Session == nil || done.User.Role != domain.InstanceUser {
		t.Fatalf("%+v %v", done, err)
	}
	if m, _ := f.St.ListMemberships(ctx, store.MembershipFilter{UserID: done.User.ID}); len(m) != 1 || m[0].ScopeID != done.User.PersonalWorkspaceID {
		t.Errorf("they may do more than in their own workspace: %+v", m)
	}
	if _, _, err := f.Auth.Login(ctx, "new@example.com", "their own words here", someIP); err != nil {
		t.Errorf("without the main instance: %v", err)
	}
	// Nobody checked that address. Whoever proves it later through another provider does not land in this
	// account, and reads why.
	pv, theirs := f.provider(t, nil), alice("sub", "real-new", "email", "new@example.com")
	_, err = f.login(t, pv, theirs, "")
	if wantCode(t, err, "address_not_checked"); !strings.Contains(err.Error(), "ask an admin here to delete that account") {
		t.Error(err)
	}
	unchecked := func(want ...string) {
		t.Helper()
		got, err := sso.Unproven(ctx, f.St, []string{f.Owner.ID, done.User.ID})
		if err != nil || len(got) != len(want) || len(want) == 1 && !got[want[0]] {
			t.Errorf("%v %v, want %v", got, err, want)
		}
		if v := f.status(t); v.Accounts != len(want) {
			t.Errorf("an admin reads of %d", v.Accounts)
		}
	}
	unchecked(done.User.ID)
	if end, err := f.svc.CutOff(f.Ctx(f.Owner), f.P(t, f.Owner)); err != nil || end.Accounts != 1 {
		t.Errorf("a cut-off names those it leaves: %+v %v", end, err)
	}
	if _, _, err := f.Auth.Login(ctx, "new@example.com", "their own words here", someIP); err != nil {
		t.Errorf("which is why: %v", err)
	}
	// The person signs in and connects a provider that checked the address: from then on it is theirs.
	if _, err := f.login(t, pv, alice("sub", "other", "email", "somebody.else@example.com"), done.User.ID); err != nil {
		t.Fatal(err)
	}
	unchecked(done.User.ID)
	if err := f.svc.Unlink(ctx, f.P(t, done.User), pv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.login(t, pv, theirs, done.User.ID); err != nil {
		t.Fatal(err)
	}
	unchecked()
}

// TestDisconnectedWhileConfirming: an admin's connection is removed while their password is asked for. It does
// not come back with the password: that would connect somebody without telling them.
func TestDisconnectedWhileConfirming(t *testing.T) {
	f := follow(t)
	ctx := context.Background()
	f.connects(t, "usr_owner", f.Owner)
	res, err := f.comes(t, person("usr_owner", f.Owner.Email))
	if err != nil || res.Arrival == "" {
		t.Fatalf("%+v %v", res, err)
	}
	f.Auth.PasswordPolicy = func(context.Context, *domain.User) error { // between the first look and the transaction
		return f.St.DeleteSSOIdentity(ctx, domain.SSOMain, "usr_owner")
	}
	_, err = f.svc.Settle(ctx, nil, res.Arrival, sso.SettleInput{Password: teamstest.Password}, someIP)
	wantCode(t, err, "arrival_gone")
	if l := f.people(t); len(l) != 0 {
		t.Errorf("connected again: %+v", l)
	}
}

// TestMainIsSelf: a code of this very instance, which an admin with two tabs pastes into the wrong one.
func TestMainIsSelf(t *testing.T) {
	f := follow(t)
	was := f.main.id
	f.main.with(func() { f.main.id = here })
	for _, check := range []bool{true, false} {
		_, err := f.svc.UseMain(f.Ctx(f.Owner), req, f.P(t, f.Owner), f.main.code(), check)
		wantCode(t, err, "main_is_self")
	}
	f.main.with(func() { f.main.id = was })
	if v := f.status(t); v.State != "on" || v.InstanceID != was {
		t.Errorf("%+v", v)
	}
}

// TestOldSetupCode: whoever enters one reads what to do about it, whichever way the main instance says no.
func TestOldSetupCode(t *testing.T) {
	f := follow(t)
	for _, refuse := range []string{"invalid_client", "unknown_client"} {
		f.main.with(func() { f.main.refuse = refuse })
		for _, check := range []bool{true, false} {
			_, err := f.svc.UseMain(f.Ctx(f.Owner), req, f.P(t, f.Owner), f.main.code(), check)
			wantCode(t, err, "setup_code_over")
		}
	}
	f.main.with(func() { f.main.refuse = "" })
	if v := f.status(t); v.State != "on" {
		t.Errorf("a wrong code changed what was there: %+v", v)
	}
}

// TestMainOtherVersion: an older version has none of this, a newer one has more of it.
func TestMainOtherVersion(t *testing.T) {
	f := follow(t)
	m := f.main
	f.connects(t, "usr_user", f.User)
	m.with(func() {
		m.keys = []jose.JSONWebKey{{Key: &newIDP(t).key.PublicKey, KeyID: "rsa", Algorithm: "RS256", Use: "sig"}, {Key: &m.key.PublicKey, KeyID: m.kid, Algorithm: "ES256", Use: "sig"}}
		m.claims = func(c map[string]any) { c["new_in_2030"] = map[string]any{"x": 1} }
	})
	if res, err := f.comes(t, person("usr_user", f.User.Email)); err != nil || res.Principal == nil {
		t.Errorf("a newer one: %v", err)
	}
	m.with(func() { m.old = true })
	f.now = f.now.Add(time.Minute)
	_, _, err := f.svc.StartMain(context.Background(), "/")
	wantCode(t, err, "main_other_version")
	if v := f.status(t); v.State != "problem" || !strings.Contains(v.Detail, "sudo kild update") {
		t.Errorf("%+v", v)
	}
	if d, err := f.svc.MainDoor(context.Background(), true); err != nil || d.Open || d.Name != "Frankfurt" || !strings.Contains(d.Detail, "Sign in with your password for this instance") {
		t.Errorf("%+v %v", d, err)
	}
}

// TestSecretRotates: the follower changes its secret by itself, and nobody else learns when.
func TestSecretRotates(t *testing.T) {
	f := follow(t)
	secret := func() string {
		pv, err := f.St.GetSSOProvider(context.Background(), domain.SSOMain)
		if err != nil {
			t.Fatal(err)
		}
		return pv.ClientSecret
	}
	was := secret()
	f.now = f.now.Add(89 * 24 * time.Hour)
	f.status(t)
	if secret() != was {
		t.Error("too early")
	}
	f.now = f.now.Add(2 * 24 * time.Hour)
	f.status(t)
	if secret() == was {
		t.Error("the secret is the same after 91 days")
	}
	f.now = f.now.Add(time.Minute)
	f.status(t)
	last := f.main.asked[len(f.main.asked)-1]
	if last.Secret != "lasting-2" || last.NewSecret || last.Instance != here || last.SessionSeconds <= 0 {
		t.Errorf("%+v", last)
	}
}
