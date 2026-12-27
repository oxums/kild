package reglogin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGitHub signs in one account through the device flow. Its registry is f.hub.
type fakeGitHub struct {
	*httptest.Server
	mu       sync.Mutex
	f        *fixture
	answers  []string // to each question for the token, before it says yes
	expires  bool     // tokens end after 8 hours and come with a refresh token
	n        int      // tokens given out
	refreshs int
	refresh  string // the one that works
	noDevice bool
	badTaker bool // its registry takes none of them
	scope    string
	busy     string // the answer to every renewal
	revoked  bool   // its API says no to every token
}

func newGitHub(t *testing.T, file map[string]any) (*fixture, *fakeGitHub) {
	g := &fakeGitHub{expires: true}
	g.Server = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.Close)
	all := map[string]any{"registry.github.url": g.URL, "registry.github.api_url": g.URL}
	for k, v := range file {
		all[k] = v
	}
	g.f = newFixture(t, all)
	return g.f, g
}

func (g *fakeGitHub) token() map[string]any {
	g.n++
	tok := fmt.Sprintf("ghu_token_%d_0123456789", g.n)
	if !g.badTaker {
		g.f.hub.mu.Lock()
		g.f.hub.users[tok] = "octocat"
		g.f.hub.mu.Unlock()
	}
	out := map[string]any{"access_token": tok, "token_type": "bearer", "scope": "read:packages"}
	if g.expires {
		g.refresh = fmt.Sprintf("ghr_%d", g.n)
		out["refresh_token"], out["expires_in"] = g.refresh, 28800
	}
	return out
}

func (g *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	say := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.FormValue("client_secret") != "" {
		say(map[string]string{"error": "a client secret was sent"})
		return
	}
	switch {
	case r.URL.Path == "/login/device/code":
		g.scope = r.FormValue("scope")
		if g.noDevice {
			say(map[string]string{"error": "device_flow_disabled"})
			return
		}
		say(map[string]any{"device_code": "dev", "user_code": "WDJB-MJHT", "verification_uri": "https://github.com/login/device", "expires_in": 900, "interval": 5})
	case r.URL.Path == "/user" && g.revoked:
		w.WriteHeader(http.StatusUnauthorized)
	case r.URL.Path == "/user":
		w.Header().Set("X-OAuth-Scopes", "read:packages")
		say(map[string]string{"login": "octocat"})
	case r.FormValue("grant_type") == "refresh_token":
		g.refreshs++
		if g.busy != "" {
			say(map[string]string{"error": g.busy})
			return
		}
		if r.FormValue("refresh_token") != g.refresh {
			say(map[string]string{"error": "bad_refresh_token"})
			return
		}
		say(g.token())
	case len(g.answers) > 0:
		a := g.answers[0]
		g.answers = g.answers[1:]
		say(map[string]any{"error": a, "interval": 10})
	default:
		say(g.token())
	}
}

// connect starts a sign-in and asks for it until it ends.
func connect(t *testing.T, f *fixture, at Place) *Flow {
	t.Helper()
	fl, err := f.ConnectGitHub(f.ctx, "usr_me", Connect{Place: at})
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		f.later(time.Duration(fl.IntervalMs) * time.Millisecond)
		if fl, _, err = f.GitHubFlow(f.ctx, "usr_me", fl.ID); err != nil {
			t.Fatal(err)
		}
		if fl.State != "waiting" {
			return fl
		}
	}
	t.Fatal("it never ended")
	return nil
}

func TestConnectGitHub(t *testing.T) {
	f, g := newGitHub(t, nil)
	g.answers = []string{"authorization_pending", "slow_down"}
	fl, err := f.ConnectGitHub(f.ctx, "usr_me", Connect{Place: Place{"project", f.shop}})
	if err != nil || fl.UserCode != "WDJB-MJHT" || fl.IntervalMs != 5000 || g.scope != "read:packages" {
		t.Fatalf("%+v %v, scope %q", fl, err, g.scope)
	}
	ask := func() *Flow {
		t.Helper()
		out, _, err := f.GitHubFlow(f.ctx, "usr_me", fl.ID)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if ask(); len(g.answers) != 2 {
		t.Error("GitHub was asked before its interval was over")
	}
	if _, _, err := f.GitHubFlow(f.ctx, "usr_other", fl.ID); code(err) != "not_found" {
		t.Errorf("somebody else sees the sign-in: %v", err)
	}
	f.later(5 * time.Second)
	ask()
	f.later(5 * time.Second)
	if got := ask(); got.IntervalMs != 10000 || got.State != "waiting" {
		t.Errorf("slow_down: %+v", got)
	}
	f.later(5 * time.Second)
	if got := ask(); got.State != "waiting" {
		t.Error("the new interval was not kept")
	}
	f.later(5 * time.Second)
	got := ask()
	if got.State != "connected" || got.Login == nil || got.Login.Username != "octocat" || got.Login.Kind != KindGitHub || got.Login.ScopeID != f.shop || !got.Login.Check.OK {
		t.Fatalf("%+v", got)
	}
	if f.gets(t, f.shop, "ghcr.io/acme/x") != "ghu_token_1_0123456789" || f.gets(t, f.secret, "ghcr.io/acme/x") != "" {
		t.Error("the login is not where it belongs")
	}
	// Connecting again takes the place of the first one.
	if again := connect(t, f, Place{"project", f.shop}); again.State != "connected" || again.Login.ID != got.Login.ID {
		t.Errorf("connected again: %+v", again)
	}
	// With its id it stays where it is, also under its path.
	path := "acme"
	if _, err := f.Edit(f.ctx, got.Login.ID, Change{Path: &path}); err != nil {
		t.Fatal(err)
	}
	fl, err = f.ConnectGitHub(f.ctx, "usr_me", Connect{ID: got.Login.ID})
	if err != nil {
		t.Fatal(err)
	}
	f.later(5 * time.Second)
	if again := ask(); again.State != "connected" || again.Login.ID != got.Login.ID || again.Login.Path != path || again.Login.ScopeID != f.shop {
		t.Errorf("connected again by id: %+v", again)
	}
	// A login somebody made with a token is not replaced.
	f.add(t, Instance, "ghcr.io", "", "me", "token")
	if _, err := f.ConnectGitHub(f.ctx, "usr_me", Connect{Place: Instance}); code(err) != "login_exists" || f.gets(t, f.secret, "ghcr.io/x/y") != "token" {
		t.Errorf("over a token: %v", err)
	}
}

func TestConnectGitHubSaysNo(t *testing.T) {
	for answer, want := range map[string]string{"access_denied": "access_denied", "expired_token": "expired_token", "incorrect_client_credentials": "failed"} {
		f, g := newGitHub(t, nil)
		g.answers = []string{answer}
		if fl := connect(t, f, Instance); fl.State != "failed" || fl.Code != want || fl.Message == "" {
			t.Errorf("%s: %+v", answer, fl)
		}
	}
	f, g := newGitHub(t, nil)
	g.noDevice = true
	if _, err := f.ConnectGitHub(f.ctx, "usr_me", Connect{Place: Instance}); code(err) != "device_flow_disabled" || !strings.Contains(err.Error(), "Enable Device Flow") {
		t.Errorf("device flow off: %v", err)
	}
	// Signed in, but the registry does not take it: not "connected", and the token way is named.
	f, g = newGitHub(t, nil)
	g.badTaker = true
	if fl := connect(t, f, Instance); fl.Code != "registry_refused" || !strings.Contains(fl.Message, "github.com/settings/tokens/new") {
		t.Errorf("a registry that refuses: %+v", fl)
	}
	if f.gets(t, f.shop, "ghcr.io/acme/x") != "" {
		t.Error("a refused sign-in was kept")
	}
	f, _ = newGitHub(t, map[string]any{"registry.github.client_id": ""})
	if _, err := f.ConnectGitHub(f.ctx, "usr_me", Connect{Place: Instance}); code(err) != "github_connect_off" {
		t.Errorf("without a client id: %v", err)
	}
}

// A refresh token is spent by its first use: however many pulls wait, one
// renewal is made, and it is stored before anybody uses it.
func TestRenewal(t *testing.T) {
	f, g := newGitHub(t, nil)
	connect(t, f, Instance)
	f.later(7*time.Hour + 50*time.Minute) // ends in 10 minutes
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if got := f.gets(t, f.shop, "ghcr.io/acme/x"); got != "ghu_token_2_0123456789" {
				t.Errorf("a waiting pull got %q", got)
			}
		})
	}
	wg.Wait()
	if g.refreshs != 1 {
		t.Errorf("%d renewals", g.refreshs)
	}
	// Any other answer than "this refresh token is no good" ends nothing, and pulls do not ask again at once.
	f.later(9 * time.Hour)
	g.busy = "rate_limited"
	for range 3 {
		if _, err := f.For(f.ctx, f.shop, "ghcr.io/acme/x"); code(err) != "unreachable" {
			t.Errorf("GitHub is busy: %v", err)
		}
	}
	if g.refreshs != 2 {
		t.Errorf("a busy GitHub was asked %d times", g.refreshs-1)
	}
	g.busy, g.refreshs, g.n = "", 0, 1
	f.later(2 * time.Minute)
	if got := f.gets(t, f.shop, "ghcr.io/acme/x"); got != "ghu_token_2_0123456789" {
		t.Errorf("after a while: %q", got)
	}
	// Another Kild process on the same store reads the new pair.
	other := New(f.Options)
	if a, err := other.For(f.ctx, f.shop, "ghcr.io/acme/x"); err != nil || a.Password != "ghu_token_2_0123456789" {
		t.Errorf("after a restart: %+v %v", a, err)
	}

	// The registry stops taking the token early: renewed once, and it goes on.
	f.hub.mu.Lock()
	delete(f.hub.users, "ghu_token_2_0123456789")
	f.hub.mu.Unlock()
	f.later(6 * time.Minute)
	if got := f.gets(t, f.shop, "ghcr.io/acme/x"); got != "ghu_token_3_0123456789" || g.refreshs != 2 {
		t.Errorf("after a 401: %q, %d renewals", got, g.refreshs)
	}

	// Revoked: it says so, is not asked for again and again, and can be connected again.
	g.mu.Lock()
	g.refresh = "revoked"
	g.mu.Unlock()
	f.later(8 * time.Hour)
	for range 3 {
		if _, err := f.For(f.ctx, f.shop, "ghcr.io/acme/x"); code(err) != "github_ended" {
			t.Errorf("a revoked account: %v", err)
		}
	}
	if g.refreshs != 3 {
		t.Errorf("a revoked account was renewed %d times", g.refreshs-2)
	}
	p, _ := f.Picker(f.ctx)
	if l := p.Login([]Place{Instance}, "ghcr.io/x/y"); l == nil || l.Ended == "" {
		t.Errorf("the list does not say that it ended: %+v", l)
	}
	if fl := connect(t, f, Instance); fl.State != "connected" || fl.Login.Ended != "" {
		t.Errorf("connected again: %+v", fl)
	}
	f.gets(t, f.shop, "ghcr.io/acme/x")
}

// While GitHub does not answer, a token that still works is used.
func TestRenewalWhileGitHubIsAway(t *testing.T) {
	f, g := newGitHub(t, nil)
	connect(t, f, Instance)
	f.later(7*time.Hour + 50*time.Minute)
	g.Close()
	if got := f.gets(t, f.shop, "ghcr.io/acme/x"); got != "ghu_token_1_0123456789" {
		t.Errorf("got %q", got)
	}
	f.later(20 * time.Minute)
	if _, err := f.For(f.ctx, f.shop, "ghcr.io/acme/x"); code(err) != "unreachable" {
		t.Errorf("an ended token without GitHub: %v", err)
	}
}

// An app with expiring tokens turned off gives no refresh token.
func TestConnectWithoutExpiry(t *testing.T) {
	f, g := newGitHub(t, nil)
	g.expires = false
	connect(t, f, Instance)
	f.later(300 * 24 * time.Hour)
	if got := f.gets(t, f.shop, "ghcr.io/acme/x"); got != "ghu_token_1_0123456789" || g.refreshs != 0 {
		t.Errorf("got %q after %d renewals", got, g.refreshs)
	}
	// Its registry says no: only GitHub's own no ends the account.
	f.hub.mu.Lock()
	delete(f.hub.users, "ghu_token_1_0123456789")
	f.hub.mu.Unlock()
	f.later(time.Hour)
	f.gets(t, f.shop, "ghcr.io/acme/x")
	g.revoked = true
	f.later(time.Hour)
	if _, err := f.For(f.ctx, f.shop, "ghcr.io/acme/x"); code(err) != "github_ended" {
		t.Errorf("a revoked token: %v", err)
	}
}
