package api_test

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/oxums/kild/core/api"
	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/sso"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/tokens"
)

// One instance signs people in on two others, all three in this process and over real HTTP. The refusals
// that need a main instance that lies are in core/sso/main_test.go, those that need a clock in
// core/peerauth/peerauth_test.go.

// jars keeps the cookies of servers on one machine apart by port, as their names do in real life.
type jars struct {
	mu sync.Mutex
	of map[string]http.CookieJar
}

func (j *jars) jar(u *url.URL) http.CookieJar {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.of[u.Host] == nil {
		j.of[u.Host], _ = cookiejar.New(nil)
	}
	return j.of[u.Host]
}

func (j *jars) SetCookies(u *url.URL, c []*http.Cookie) { j.jar(u).SetCookies(u, c) }
func (j *jars) Cookies(u *url.URL) []*http.Cookie       { return j.jar(u).Cookies(u) }

// browser is one person's, and visits several instances.
type browser struct{ hc *http.Client }

func newBrowser() *browser {
	return &browser{&http.Client{Jar: &jars{of: map[string]http.CookieJar{}}, Timeout: 20 * time.Second}}
}

func (b *browser) at(h *harness) *client { return &client{h: h, hc: b.hc, hdr: http.Header{}} }

const password = "correct horse battery" // of everybody, on every instance

func (b *browser) signsIn(h *harness, email string) *browser {
	h.t.Helper()
	b.at(h).ok("POST", "/v1/session", map[string]string{"email": email, "password": password}, nil)
	return b
}

// goes opens a page of h and says where the browser ends up.
func (b *browser) goes(h *harness, path string) *url.URL {
	h.t.Helper()
	res, err := b.hc.Get(h.srv.URL + path)
	if err != nil {
		h.t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.Request.URL
}

// sent is where the answer at address sends the browser, "" when it shows a page.
func (b *browser) sent(t *testing.T, address string) string {
	t.Helper()
	hc := *b.hc
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := hc.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	to, err := res.Location()
	if err != nil {
		return ""
	}
	// Go reads /\evil.test as a path, and a browser as another address. It also drops tabs and line ends.
	if raw := res.Header.Get("Location"); len(raw) > 1 && raw[0] == '/' && strings.ContainsAny(raw[1:2], "/\\\t\r\n") {
		t.Errorf("%s sends a browser out of this instance: %q", address, raw)
	}
	return to.String()
}

// stops is goes, but the browser stays before the first address that begins with prefix.
func (b *browser) stops(h *harness, path, prefix string) *url.URL {
	h.t.Helper()
	was, now := "", h.srv.URL+path
	for range 10 {
		if was, now = now, b.sent(h.t, now); strings.HasPrefix(now, prefix) {
			u, _ := url.Parse(now)
			return u
		}
		if now == "" {
			break
		}
	}
	h.t.Fatalf("it never came to %s, but to %s", prefix, was)
	return nil
}

func at(h *harness, u *url.URL) string {
	if s := u.String(); strings.HasPrefix(s, h.srv.URL) {
		return strings.TrimPrefix(s, h.srv.URL)
	}
	return u.String()
}

type mainEnd struct {
	Why, By                           string
	Sessions, Made, Accesses, SignIns int
}

type mainView struct {
	State, Name, URL, InstanceID, By, Title, Detail, Admins string
	SilentSince                                             *time.Time
	End                                                     *mainEnd
	Connected, Sessions, Made, Accesses                     int
	You                                                     bool
}

type issuerView struct {
	Enabled               bool
	Issuer, Title, Detail string
	Clients               []struct {
		PeerID, State, By string
		Everyone          bool
		SignedIn          int
	}
	Untold []struct{ Name, URL string }
}

type sessionOf struct {
	User                     struct{ ID, Email, Role string }
	ThroughMain, MustConfirm bool
}

type welcome struct {
	Kind, Main, Name, Email, You string
	Ready, Password, Create      bool
	Ask                          []string
}

// offers has a make a setup code for b, which it has on its page.
func offers(t *testing.T, a *harness, ada *client, b *harness) (peerID, code string) {
	t.Helper()
	a.set("server.public_url", a.srv.URL)
	var v issuerView
	if ada.ok("PATCH", "/v1/peers/issuer", map[string]any{"enabled": true}, &v); !v.Enabled || v.Title != "" {
		t.Fatalf("%+v", v)
	}
	var l struct{ Items []peerView }
	ada.ok("GET", "/v1/peers", nil, &l)
	i := slices.IndexFunc(l.Items, func(p peerView) bool { return p.Peer.URL == b.srv.URL })
	if i >= 0 {
		peerID = l.Items[i].Peer.ID
	} else {
		peerID = addPeer(ada, b).Peer.ID
	}
	var o struct{ Code, Command, Page string }
	if res := ada.do("POST", "/v1/peers/"+peerID+"/signin/offer", nil, &o); res.StatusCode != http.StatusOK || res.Header.Get("Cache-Control") != "no-store" || o.Command != "kild peers main use "+o.Code || o.Page != b.srv.URL+"/settings/instances?main=true" {
		t.Fatalf("%d %+v", res.StatusCode, o)
	}
	return peerID, o.Code
}

// follow has b take its people from a, as one admin of each does it.
func follow(t *testing.T, b *harness, bob *client, a *harness, ada *client) (peerID string) {
	t.Helper()
	b.set("peers.signin.check_timeout", 20_000) // a slow machine is not what these tests are about
	peerID, code := offers(t, a, ada, b)
	var used struct {
		Plan struct {
			Name, URL, Admins string
			Stay, Again       int
		}
		Main mainView
	}
	bob.ok("PUT", "/v1/peers/main", map[string]any{"code": code, "check": true}, &used)
	if used.Plan.URL != a.srv.URL || used.Plan.Admins != "confirm" || used.Main.State == "on" {
		t.Fatalf("said before anything is saved: %+v", used)
	}
	if bob.ok("PUT", "/v1/peers/main", map[string]any{"code": code}, &used); used.Main.State != "on" || used.Main.URL != a.srv.URL || used.Main.By != "Ada" {
		t.Fatalf("%+v", used)
	}
	return peerID
}

func (c *client) session() (s sessionOf) {
	c.h.t.Helper()
	c.ok("GET", "/v1/session", nil, &s)
	return s
}

func (c *client) mainView() (v mainView) {
	c.h.t.Helper()
	c.ok("GET", "/v1/peers/main", nil, &v)
	return v
}

const startAt = "/v1/peers/signin/start?to="

// connects signs somebody of a in on b for the first time: they show the password they have there.
func (b *browser) connects(there *harness, email string) sessionOf {
	there.t.Helper()
	if u := at(there, b.goes(there, startAt+"/projects")); u != "/signin/connect" {
		there.t.Fatalf("the first time leads to %s", u)
	}
	var done struct {
		Session  sessionOf
		Redirect string
		Until    time.Time
	}
	b.at(there).ok("POST", "/v1/peers/main/confirm", map[string]any{"email": email, "password": password}, &done)
	if done.Redirect != "/projects" || done.Session.User.Email != email || !done.Session.ThroughMain || done.Session.MustConfirm || !done.Until.After(time.Now()) {
		there.t.Fatalf("%+v", done)
	}
	return done.Session
}

func (c *client) audited(query string) (out []struct{ Action, ActorKind, ActorID string }) {
	c.h.t.Helper()
	var l struct {
		Items []struct{ Action, ActorKind, ActorID string }
	}
	c.ok("GET", "/v1/audit?"+query, nil, &l)
	return l.Items
}

// mcp calls a tool over an MCP connection that holds the key of this browser's session, which people can copy
// out of their own cookies, and returns what the answer says.
func (c *client) mcp(query, tool string, args map[string]any) string {
	c.h.t.Helper()
	said, err := c.mcpAsks(query, tool, args)
	if err != nil {
		c.h.t.Fatalf("%s over MCP: %+v", tool, err)
	}
	return said
}

func (c *client) mcpAsks(query, tool string, args map[string]any) (string, any) {
	c.h.t.Helper()
	u, _ := url.Parse(c.h.srv.URL)
	key := ""
	for _, k := range c.hc.Jar.Cookies(u) {
		if k.Name == auth.CookieName {
			key = k.Value
		}
	}
	var out struct {
		Result struct{ Content []struct{ Text string } }
		Error  any
	}
	c.do("POST", "/mcp?"+query, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}}, &out,
		"Authorization: Bearer "+key, "MCP-Protocol-Version: 2026-07-28", "Mcp-Method: tools/call", "Mcp-Name: "+tool)
	if len(out.Result.Content) != 1 {
		return "", out
	}
	return out.Result.Content[0].Text, nil
}

func (c *client) told(title string) bool {
	c.h.t.Helper()
	var l struct{ Items []struct{ Title string } }
	c.ok("GET", "/v1/me/notifications", nil, &l)
	return slices.ContainsFunc(l.Items, func(n struct{ Title string }) bool { return strings.Contains(n.Title, title) })
}

// TestOneSignIn: signed in on a, a person is let in on b and on c with one click, as who they are there and
// with the rights they have there.
func TestOneSignIn(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	c, cid := peerHarness(t)
	ada.ok("PATCH", "/v1/instance", map[string]string{"name": "Frankfurt"}, nil)
	onA, onC := follow(t, b, bob, a, ada), ""
	onC = follow(t, c, cid, a, ada)
	a.user(ada, "eve@example.com", "user")
	b.user(bob, "eve.m@b.example", "user")
	c.user(cid, "eve@example.com", "admin")

	eve := newBrowser()
	u := eve.goes(b, startAt+url.QueryEscape("/projects?tab=1"))
	if !strings.HasPrefix(at(a, u), "/signin?next=%2Fv1%2Fpeers%2Fissuer%2Fauthorize") {
		t.Fatalf("nobody is signed in on the main instance, and it goes to %s", u)
	}
	eve.signsIn(a, "eve@example.com")
	if u = eve.goes(a, u.Query().Get("next")); at(b, u) != "/signin/connect" {
		t.Fatalf("after signing in there: %s", u)
	}
	eveB := eve.at(b)
	eveB.fails(http.StatusUnauthorized, "", "GET", "/v1/projects", nil) // nobody yet
	var w welcome
	eveB.ok("GET", "/v1/peers/main/confirm", nil, &w)
	if w.Kind != "connect" || w.Main != "Frankfurt" || w.Email != "eve@example.com" || w.You != "" || w.Ready || !w.Password || w.Create || !slices.Equal(w.Ask, []string{"Ada"}) {
		t.Errorf("%+v", w)
	}
	eveB.fails(http.StatusUnauthorized, "", "POST", "/v1/peers/main/confirm", map[string]any{"email": "eve.m@b.example", "password": "a guess"})
	eveB.fails(http.StatusForbidden, "sso_no_account", "POST", "/v1/peers/main/confirm", map[string]any{"create": true, "password": password})
	var done struct {
		Session  sessionOf
		Redirect string
	}
	eveB.ok("POST", "/v1/peers/main/confirm", map[string]any{"email": "eve.m@b.example", "password": password}, &done)
	if done.Redirect != "/projects?tab=1" || done.Session.User.Email != "eve.m@b.example" || done.Session.User.Role != "user" {
		t.Errorf("%+v", done)
	}
	eveB.fails(http.StatusGone, "arrival_gone", "GET", "/v1/peers/main/confirm", nil)

	// From then on it is one click, also in another browser, and nothing at all for whoever is signed in.
	eveB.ok("DELETE", "/v1/session", nil, nil)
	if u = eve.goes(b, startAt+url.QueryEscape("/projects?tab=1")); at(b, u) != "/projects?tab=1" {
		t.Errorf("the second time: %s", u)
	}
	phone := newBrowser().signsIn(a, "eve@example.com")
	if u = phone.goes(b, startAt+"/activity"); at(b, u) != "/activity" {
		t.Errorf("in another browser: %s", u)
	}
	if s := phone.at(b).session(); s.User.Email != "eve.m@b.example" || !s.ThroughMain || !s.MustConfirm {
		t.Errorf("%+v", s)
	}
	if to := phone.sent(t, b.srv.URL+startAt+"/activity"); to != b.srv.URL+"/activity" {
		t.Errorf("signed in already, and sent to %s", to)
	}

	// On c the account has the same address and is an admin: neither helps, and nobody is one there who was not before.
	if u = eve.goes(c, startAt+"/"); at(c, u) != "/signin/connect" {
		t.Errorf("on the third one: %s", u)
	}
	if s := eve.connects(c, "eve@example.com"); s.User.Role != "admin" {
		t.Errorf("%+v", s)
	}
	if u = phone.goes(c, startAt+"/"); at(c, u) != "/signin/connect" {
		t.Errorf("an admin comes in without a word in another browser: %s", u)
	}
	if phone.at(c).ok("GET", "/v1/peers/main/confirm", nil, &w); w.Kind != "confirm" || w.You != "" {
		t.Errorf("%+v", w)
	}
	phone.at(c).fails(http.StatusUnauthorized, "", "GET", "/v1/projects", nil)

	// What the admins see, on both sides.
	v := bob.mainView()
	if v.State != "on" || v.Name != "Frankfurt" || v.Connected != 1 || v.Sessions != 2 || v.You {
		t.Errorf("%+v", v)
	}
	var people struct {
		Items []struct {
			UserID, Email string
			LastAt        time.Time
		}
	}
	if bob.ok("GET", "/v1/peers/main/people", nil, &people); len(people.Items) != 1 || people.Items[0].Email != "eve@example.com" || people.Items[0].LastAt.IsZero() {
		t.Errorf("%+v", people)
	}
	var i issuerView
	if ada.ok("GET", "/v1/peers/issuer", nil, &i); len(i.Clients) != 2 || i.Clients[0].SignedIn != 1 || i.Issuer != a.srv.URL+"/v1/peers/issuer" {
		t.Errorf("%+v", i)
	}
	for q, want := range map[string]int{"action=peer.signin.issued": 6, "action=peer.signin.offered": 2, "action=peer.signin.used": 2} {
		if n := len(ada.audited(q)); n != want {
			t.Errorf("%s on the main instance: %d", q, n)
		}
	}
	l := bob.audited("actorKind=main")
	if n := len(slices.DeleteFunc(l, func(e struct{ Action, ActorKind, ActorID string }) bool { return e.Action != "auth.sso_signed_in" })); n != 3 {
		t.Errorf("%d sign-ins in the log there: %+v", n, l)
	}
	type cards struct {
		Items []struct {
			Main   bool
			SignIn string
		}
	}
	var onAs, onBs cards
	if ada.ok("GET", "/v1/peers", nil, &onAs); len(onAs.Items) != 2 || onAs.Items[0].SignIn != "on" || onAs.Items[1].SignIn != "on" || onAs.Items[0].Main {
		t.Errorf("%+v", onAs)
	}
	addPeer(bob, a)
	if bob.ok("GET", "/v1/peers", nil, &onBs); len(onBs.Items) != 1 || !onBs.Items[0].Main || onBs.Items[0].SignIn != "" {
		t.Errorf("%+v", onBs)
	}
	eventually(t, "both admins to hear it", func() bool { return bob.told("People sign in here with accounts of Frankfurt") })
	eventually(t, "Eve to hear it", func() bool { return eveB.told("Your account was connected to eve@example.com on Frankfurt") })

	// Signing out everywhere on the main instance reaches the others, and so does turning the account off.
	eve.at(a).ok("POST", "/v1/me/sessions/revoke-others?confirm=true", nil, nil)
	eventually(t, "Eve's sessions there to end", func() bool {
		return phone.at(b).do("GET", "/v1/session", nil, nil).StatusCode == http.StatusUnauthorized
	})
	if s := bob.mainView(); s.Sessions != 0 || s.Connected != 1 {
		t.Errorf("%+v", s)
	}
	if u = eve.goes(b, startAt+"/"); at(b, u) != "/" {
		t.Errorf("this browser is still signed in on the main instance: %s", u)
	}
	ada.ok("PATCH", "/v1/team/users/"+eve.at(a).session().User.ID, map[string]any{"disabled": true}, nil)
	eventually(t, "a disabled account to be signed out there", func() bool { return eveB.do("GET", "/v1/session", nil, nil).StatusCode == http.StatusUnauthorized })
	eve.signsIn(b, "eve.m@b.example") // the account there has nothing to do with it

	// Who may use it is decided there, and removing the card ends it.
	ada.fails(http.StatusPreconditionRequired, "confirmation_required", "DELETE", "/v1/peers/"+onA+"/signin", nil)
	ada.ok("DELETE", "/v1/peers/"+onA+"/signin?confirm=true", nil, &i)
	if len(i.Clients) != 1 || i.Clients[0].PeerID != onC {
		t.Errorf("%+v", i)
	}
	b.set("peers.signin.check_every", 1000)
	eventually(t, "the other one to notice", func() bool { return bob.mainView().State == "ended" })
	if u = newBrowser().goes(b, startAt+"/activity"); u.Path != "/signin" || u.Query().Get("next") != "/activity" || u.Query().Get("sso_error") == "" {
		t.Errorf("after it ended: %s", u)
	}
}

// TestBackBeforeTold: somebody signs out everywhere while the other instance cannot be told, and comes back.
// It hears that first, so their old sessions there end and they are let in at the first try.
func TestBackBeforeTold(t *testing.T) {
	var work *jobs.Runner
	a, ada := peerHarness(t, func(o *api.Options) { work = o.Jobs })
	b, bob := peerHarness(t)
	follow(t, b, bob, a, ada)
	a.user(ada, "eve@example.com", "user")
	b.user(bob, "eve.m@b.example", "user")
	eve, phone := newBrowser().signsIn(a, "eve@example.com"), newBrowser().signsIn(a, "eve@example.com")
	eve.connects(b, "eve.m@b.example")
	phone.goes(b, startAt+"/")
	_ = work.Stop(t.Context())
	eve.at(a).ok("POST", "/v1/me/sessions/revoke-others?confirm=true", nil, nil)
	var i issuerView
	if ada.ok("GET", "/v1/peers/issuer", nil, &i); len(i.Untold) != 1 || bob.mainView().Sessions != 2 {
		t.Fatalf("told already? %+v %+v", i, bob.mainView())
	}
	eve.at(b).ok("DELETE", "/v1/session", nil, nil)
	if u := eve.goes(b, startAt+"/activity"); at(b, u) != "/activity" || !eve.at(b).session().ThroughMain {
		t.Errorf("it leads to %s", u)
	}
	if res := phone.at(b).do("GET", "/v1/session", nil, nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("the other browser is still signed in there: %d", res.StatusCode)
	}
	i = issuerView{}
	if ada.ok("GET", "/v1/peers/issuer", nil, &i); len(i.Untold) != 0 {
		t.Errorf("%+v", i)
	}
}

// TestBothSidesAgree: what two servers settle between them, with both of them real: a key that was replaced,
// a secret that is renewed, and one that leaves and comes back.
func TestBothSidesAgree(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	follow(t, b, bob, a, ada)
	b.set("peers.signin.check_every", 1000)
	a.user(ada, "eve@example.com", "user")
	b.user(bob, "eve.m@b.example", "user")
	eve := newBrowser().signsIn(a, "eve@example.com")
	eve.connects(b, "eve.m@b.example")
	comesIn := func(after string) {
		t.Helper()
		_ = eve.at(b).do("DELETE", "/v1/session", nil, nil)
		if u := eve.goes(b, startAt+"/activity"); at(b, u) != "/activity" {
			t.Errorf("after %s it leads to %s", after, u)
		}
	}

	ada.ok("POST", "/v1/peers/issuer/rotate?confirm=true", nil, nil)
	comesIn("a new key")

	kept := func() (r *store.Record, m map[string]any) {
		t.Helper()
		r, err := b.st.GetRecord(context.Background(), sso.KindMain, domain.SSOMain)
		if err != nil || json.Unmarshal(r.Data, &m) != nil {
			t.Fatal(err)
		}
		return r, m
	}
	r, m := kept()
	m["secretAt"] = time.Now().AddDate(-10, 0, 0)
	r.Data, _ = json.Marshal(m)
	if err := b.st.PutRecord(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it to ask for a new secret", func() bool {
		b.client().ok("GET", "/v1/peers/signin", nil, nil)
		_, m := kept()
		at, err := time.Parse(time.RFC3339, m["secretAt"].(string))
		return err == nil && time.Since(at) < time.Hour
	})
	comesIn("a new secret")

	state := func() string {
		t.Helper()
		var i issuerView
		if ada.ok("GET", "/v1/peers/issuer", nil, &i); len(i.Clients) != 1 {
			t.Fatalf("%+v", i)
		}
		return i.Clients[0].State
	}
	bob.ok("DELETE", "/v1/peers/main", nil, nil)
	eventually(t, "the main instance to hear that it left", func() bool { return state() == "left" })
	bob.ok("PUT", "/v1/peers/main", map[string]any{}, nil)
	if s := state(); s != "on" {
		t.Errorf("it is back, and the main instance says %q", s)
	}
	comesIn("coming back")
}

// TestMainChangesThings: what the admins of the main instance change, with both servers real: a new setup code
// for people who are connected, its name, signing nobody in for a while, a person deleted, the card removed.
func TestMainChangesThings(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	peerID := follow(t, b, bob, a, ada)
	b.set("peers.signin.check_every", 1000)
	a.user(ada, "eve@example.com", "user")
	b.user(bob, "eve.m@b.example", "user")
	eve := newBrowser().signsIn(a, "eve@example.com")
	eve.connects(b, "eve.m@b.example")
	seen := func(what string, ok func(v mainView) bool) {
		t.Helper()
		eventually(t, what, func() bool { return ok(bob.mainView()) })
	}
	comesIn := func(after string) {
		t.Helper()
		_ = eve.at(b).do("DELETE", "/v1/session", nil, nil)
		if u := eve.goes(b, startAt+"/activity"); at(b, u) != "/activity" {
			t.Errorf("after %s it leads to %s", after, u)
		}
	}

	_, code := offers(t, a, ada, b)
	bob.ok("PUT", "/v1/peers/main", map[string]any{"code": code}, nil)
	if v := bob.mainView(); v.State != "on" || v.Connected != 1 || v.Sessions != 1 {
		t.Errorf("a new setup code from the same one: %+v", v)
	}
	comesIn("a new setup code")

	ada.ok("PATCH", "/v1/instance", map[string]string{"name": "Frankfurt"}, nil)
	seen("its new name", func(v mainView) bool { return v.Name == "Frankfurt" })

	ada.ok("PATCH", "/v1/peers/issuer", map[string]any{"enabled": false}, nil)
	seen("it to sign nobody in", func(v mainView) bool { return v.State == "problem" && strings.Contains(v.Detail, "signs nobody in") })
	if u := newBrowser().goes(b, startAt+"/activity"); !strings.HasPrefix(at(b, u), "/signin") {
		t.Errorf("it leads to %s", u)
	}
	ada.ok("PATCH", "/v1/peers/issuer", map[string]any{"enabled": true}, nil)
	seen("it to sign people in again", func(v mainView) bool { return v.State == "on" && v.Connected == 1 })
	comesIn("a while without it")

	b.set("server.public_url", "http://elsewhere.example")
	seen("the wrong address of this one", func(v mainView) bool { return v.State == "problem" && strings.Contains(v.Detail, "elsewhere.example") })
	b.set("server.public_url", b.srv.URL)
	seen("the right address", func(v mainView) bool { return v.State == "on" })
	comesIn("a wrong address")

	id := eve.at(a).session().User.ID
	ada.ok("DELETE", "/v1/team/users/"+id+"?confirm=eve@example.com", nil, nil)
	eventually(t, "her session here to end", func() bool {
		return eve.at(b).do("GET", "/v1/session", nil, nil).StatusCode == http.StatusUnauthorized
	})

	var l struct{ Items []peerView }
	ada.ok("GET", "/v1/peers", nil, &l)
	i := slices.IndexFunc(l.Items, func(p peerView) bool { return p.Peer.ID == peerID })
	ada.ok("DELETE", "/v1/peers/"+peerID+"?confirm="+url.QueryEscape(l.Items[i].Peer.Name), nil, nil)
	seen("the end", func(v mainView) bool { return v.State == "ended" })
	if !bob.told("Frankfurt signs nobody in here any more") {
		t.Error("the admins here are not told")
	}
	newBrowser().signsIn(b, "eve.m@b.example")
}

// TestIssuerIsStandard: the unchanged go-oidc and oauth2 packages sign somebody in with it, reading its
// discovery document and its keys themselves.
func TestIssuerIsStandard(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	_, code := offers(t, a, ada, b)
	var c sso.SetupCode
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(code, "kild_main_"))
	if err != nil || json.Unmarshal(raw, &c) != nil {
		t.Fatal(code)
	}
	callback := b.srv.URL + "/v1/sso/main/callback"
	var self struct{ ID string }
	bob.ok("GET", "/v1/instance", nil, &self)
	var known sso.HelloAnswer
	a.client().ok("POST", "/v1/peers/issuer/register", sso.Hello{ClientID: c.ClientID, Secret: c.Secret, Instance: self.ID, Callback: callback, Nonce: "0123456789abcdef"}, &known)

	ctx := oidc.ClientContext(context.Background(), &http.Client{Timeout: 20 * time.Second})
	provider, err := oidc.NewProvider(ctx, c.Issuer)
	if err != nil {
		t.Fatal(err)
	}
	conf := oauth2.Config{ClientID: c.ClientID, ClientSecret: known.Secret, Endpoint: provider.Endpoint(), RedirectURL: callback, Scopes: []string{oidc.ScopeOpenID, "email"}}
	pkce := oauth2.GenerateVerifier()
	there := conf.AuthCodeURL("the state", oidc.Nonce("the nonce"), oauth2.S256ChallengeOption(pkce))
	person := newBrowser().signsIn(a, "ada@example.com")
	back := person.stops(a, strings.TrimPrefix(there, a.srv.URL), callback).Query()
	if back.Get("state") != "the state" || back.Get("iss") != c.Issuer {
		t.Fatalf("%v", back)
	}
	tok, err := conf.Exchange(ctx, back.Get("code"), oauth2.VerifierOption(pkce))
	if err != nil {
		t.Fatal(err)
	}
	idt, _ := tok.Extra("id_token").(string)
	got, err := provider.Verifier(&oidc.Config{ClientID: c.ClientID}).Verify(ctx, idt)
	if err != nil || got.Subject != person.at(a).session().User.ID || got.Nonce != "the nonce" {
		t.Fatalf("%+v %v", got, err)
	}
	var claims map[string]any
	if err := got.Claims(&claims); err != nil || claims["email"] != "ada@example.com" || claims["email_verified"] != false || claims["auth_time"] == nil || !slices.Equal(claims["amr"].([]any), []any{"pwd"}) || claims["role"] != nil || claims["groups"] != nil {
		t.Errorf("%v %v", claims, err)
	}

	// The access token the standard demands opens nothing, and nobody but a browser gets a code.
	a.bearer(tok.AccessToken).fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	var pat struct{ Secret string }
	person.at(a).ok("POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "t", "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &pat)
	res := a.bearer(pat.Secret).do("GET", strings.TrimPrefix(there, a.srv.URL), nil, nil)
	if res.StatusCode != http.StatusForbidden || res.Header.Get("Location") != "" {
		t.Errorf("an access token gets %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	// A second use of the code, through the same library.
	_, err = conf.Exchange(ctx, back.Get("code"), oauth2.VerifierOption(pkce))
	if re := (*oauth2.RetrieveError)(nil); !errors.As(err, &re) || re.ErrorCode != "invalid_grant" {
		t.Errorf("twice: %v", err)
	}
	for _, path := range []string{"/authorize?client_id=x&redirect_uri=https://evil.test/", "/authorize?client_id=" + c.ClientID + "&redirect_uri=https://evil.test/"} {
		if res := person.at(a).do("GET", "/v1/peers/issuer"+path, nil, nil); res.StatusCode != http.StatusBadRequest || res.Header.Get("Location") != "" || !strings.Contains(res.Header.Get("Content-Type"), "text/html") {
			t.Errorf("%s: %d %v", path, res.StatusCode, res.Header)
		}
	}
}

// TestTakenOverMain: whoever has the database of the main instance changes a password there and signs in as
// the owner of the other one. They stand before the question for the password over here.
func TestTakenOverMain(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	follow(t, b, bob, a, ada)
	a.user(ada, "boss@example.com", "user")
	newBrowser().signsIn(a, "boss@example.com").connects(b, "ada@example.com") // the owner of b
	thief := newBrowser().signsIn(a, "boss@example.com")
	if u := thief.goes(b, startAt+"/"); at(b, u) != "/signin/connect" {
		t.Fatalf("%s", u)
	}
	for _, body := range []map[string]any{{}, {"password": "a guess"}, {"email": "ada@example.com"}, {"create": true, "password": password}, {"again": true, "password": password}} {
		if res := thief.at(b).do("POST", "/v1/peers/main/confirm", body, nil); res.StatusCode < 400 {
			t.Errorf("%v gets in: %d", body, res.StatusCode)
		}
	}
	thief.at(b).fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	b.set("peers.signin.admins", "never")
	if u := thief.goes(b, startAt+"/"); u.Path != "/signin" || u.Query().Get("sso_error") == "" {
		t.Errorf("never, and yet %s", u)
	}
}

// TestMainOfflineLocalSignIn: without the main instance the sign-in page says so, everybody gets in with
// their password, and whoever came through it stays signed in.
func TestMainOfflineLocalSignIn(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	ada.ok("PATCH", "/v1/instance", map[string]string{"name": "Frankfurt"}, nil)
	follow(t, b, bob, a, ada)
	a.user(ada, "eve@example.com", "user")
	b.user(bob, "eve.m@b.example", "user")
	eve := newBrowser().signsIn(a, "eve@example.com")
	eve.connects(b, "eve.m@b.example")
	b.set("peers.signin.check_every", 1000)
	a.srv.Close()
	var d struct {
		Name, Detail string
		Open         bool
	}
	eventually(t, "the sign-in page to notice", func() bool { b.client().ok("GET", "/v1/peers/signin", nil, &d); return !d.Open })
	if d.Name != "Frankfurt" || d.Detail != "Frankfurt does not answer. Sign in with your password for this instance." {
		t.Errorf("%+v", d)
	}
	other := newBrowser()
	u := other.goes(b, startAt+"/activity") // Open, on the page of the main instance
	if u.Path != "/signin" || u.Query().Get("next") != "/activity" || u.Query().Get("sso_error") != d.Detail {
		t.Errorf("%s", u)
	}
	if other.signsIn(b, "eve.m@b.example"); other.at(b).session().ThroughMain {
		t.Error("a password for this instance gives a session of the main one")
	}
	if s := eve.at(b).session(); !s.ThroughMain {
		t.Errorf("%+v", s)
	}
	if v := bob.mainView(); v.State != "silent" || v.SilentSince == nil || v.Title == "" || v.Detail == "" || v.Sessions != 1 {
		t.Errorf("%+v", v)
	}
}

// TestSwitchOffAlone: switching it off waits for nobody, and what it had is there when it is switched on.
func TestSwitchOffAlone(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	follow(t, b, bob, a, ada)
	a.user(ada, "eve@example.com", "user")
	b.user(bob, "eve.m@b.example", "user")
	eve := newBrowser().signsIn(a, "eve@example.com")
	eve.connects(b, "eve.m@b.example")
	b.set("peers.enabled", false)                     // the page turned off lets nobody in, and is no reason to be stuck with it
	if u := eve.goes(b, startAt+"/"); u.Path != "/" { // signed in here already
		t.Errorf("%s", u)
	}
	if u := newBrowser().signsIn(a, "eve@example.com").goes(b, startAt+"/"); u.Path != "/signin" {
		t.Errorf("%s", u)
	}
	v := bob.mainView()
	if v.State != "problem" || v.Title != "The Instances page is turned off" || v.Sessions != 1 {
		t.Errorf("%+v", v)
	}
	a.srv.Close()
	bob.ok("DELETE", "/v1/peers/main", nil, &v)
	if v.State != "off" || v.End == nil || v.End.Sessions != 1 || v.End.By != "Ada" || v.Connected != 1 || v.Sessions != 0 {
		t.Errorf("%+v %+v", v, v.End)
	}
	eve.at(b).fails(http.StatusUnauthorized, "", "GET", "/v1/projects", nil)
	if u := newBrowser().goes(b, startAt+"/"); u.Path != "/signin" {
		t.Errorf("%s", u)
	}
	bob.ok("DELETE", "/v1/peers/main", nil, &v) // twice is once
	b.set("peers.enabled", true)
	var used struct{ Main mainView }
	bob.ok("PUT", "/v1/peers/main", map[string]any{}, &used)
	if used.Main.State != "silent" || used.Main.Connected != 1 || used.Main.End != nil {
		t.Errorf("%+v", used.Main)
	}
	eventually(t, "the admins to hear both", func() bool { return bob.told("Nobody signs in here through") })
}

// TestSwitchOffOwnSession: an admin who came through the main instance shows the password for this one
// first, so nobody locks themselves out, and gets an answer though their own session ends with it.
func TestSwitchOffOwnSession(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	follow(t, b, bob, a, ada)
	b.set("peers.signin.admins", "allow")
	a.user(ada, "boss@example.com", "user")
	newBrowser().signsIn(a, "boss@example.com").connects(b, "ada@example.com")
	boss := newBrowser().signsIn(a, "boss@example.com")
	boss.goes(b, startAt+"/")
	me := boss.at(b)
	if v := me.mainView(); !v.You || v.State != "on" {
		t.Errorf("%+v", v)
	}
	me.fails(http.StatusForbidden, "confirm_password", "DELETE", "/v1/peers/main", nil)
	me.fails(http.StatusForbidden, "confirm_password", "POST", "/v1/peers/main/cut-off?confirm=true", nil)
	me.fails(http.StatusForbidden, "wrong_password", "POST", "/v1/peers/main/confirm", map[string]any{"again": true, "password": "a guess"})
	me.ok("POST", "/v1/peers/main/confirm", map[string]any{"again": true, "password": password}, nil)
	var v mainView
	if me.ok("DELETE", "/v1/peers/main", nil, &v); v.State != "off" || v.End == nil || v.End.Sessions != 2 {
		t.Errorf("%+v %+v", v, v.End)
	}
	me.fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	boss.signsIn(b, "ada@example.com")
	if l := bob.audited("action=auth.confirmed"); len(l) != 1 || l[0].ActorKind != "main" {
		t.Errorf("%+v", l)
	}
}

// TestOnlyOwnAdminOptsIn: nothing that comes from the main instance switches it on here, whoever it is.
func TestOnlyOwnAdminOptsIn(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	peerID, code := offers(t, a, ada, b)
	use := map[string]any{"code": code}
	b.user(bob, "kate@b.example", "user").fails(http.StatusForbidden, "admin_only", "PUT", "/v1/peers/main", use)
	b.client().fails(http.StatusUnauthorized, "", "PUT", "/v1/peers/main", use)
	access := signInAt(t, a, ada, peerID, bob, nil) // what a's Instances page has here, from the owner
	b.bearer(access.Token).fails(http.StatusForbidden, "peer_token", "PUT", "/v1/peers/main", use)
	b.from(a.srv.URL, access.Token).fails(http.StatusForbidden, "", "PUT", "/v1/peers/main", use)
	if res := bob.do("PUT", "/v1/peers/main", use, nil, "Origin: "+a.srv.URL, "Sec-Fetch-Site: cross-site"); res.StatusCode != http.StatusForbidden {
		t.Errorf("a page of the main instance, in the admin's own browser: %d", res.StatusCode)
	}
	if v := bob.mainView(); v.State != "none" {
		t.Fatalf("%+v", v)
	}
	bob.ok("PUT", "/v1/peers/main", use, nil)
	bob.ok("DELETE", "/v1/peers/main", nil, nil)
	offers(t, a, ada, b) // whatever they do over there now
	ada.ok("PATCH", "/v1/peers/issuer", map[string]any{"enabled": false}, nil)
	ada.ok("PATCH", "/v1/peers/issuer", map[string]any{"enabled": true}, nil)
	if v := bob.mainView(); v.State != "off" {
		t.Errorf("%+v", v)
	}
}

// TestNoChains: an instance is a main one or uses one.
func TestNoChains(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	c, cid := peerHarness(t)
	follow(t, b, bob, a, ada)
	_, code := offers(t, c, cid, a)
	ada.fails(http.StatusConflict, "is_main_itself", "PUT", "/v1/peers/main", map[string]any{"code": code})
	b.set("server.public_url", b.srv.URL)
	bob.fails(http.StatusConflict, "follows", "PATCH", "/v1/peers/issuer", map[string]any{"enabled": true})
	b.set("peers.signin.issue", true) // past that question, like a settings file
	toC := addPeer(bob, c).Peer.ID
	bob.fails(http.StatusConflict, "follows", "POST", "/v1/peers/"+toC+"/signin/offer", nil)
	var v issuerView
	if bob.ok("GET", "/v1/peers/issuer", nil, &v); !v.Enabled || v.Title == "" || v.Detail == "" {
		t.Errorf("%+v", v)
	}
	if res := b.client().do("GET", "/v1/peers/issuer/.well-known/openid-configuration", nil, nil); res.StatusCode != http.StatusConflict {
		t.Errorf("it offers itself: %d", res.StatusCode)
	}
}

// TestMadeAdminLater: somebody who is signed in through the main instance becomes an admin here. That ends
// their session, and they come in again as an admin does.
func TestMadeAdminLater(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	follow(t, b, bob, a, ada)
	a.user(ada, "eve@example.com", "user")
	b.user(bob, "eve.m@b.example", "user")
	id := newBrowser().signsIn(a, "eve@example.com").connects(b, "eve.m@b.example").User.ID
	eve, home := newBrowser().signsIn(a, "eve@example.com"), newBrowser().signsIn(b, "eve.m@b.example")
	eve.goes(b, startAt+"/")
	if s := eve.at(b).session(); s.User.Role != "user" || !s.MustConfirm {
		t.Fatalf("%+v", s)
	}
	bob.ok("PATCH", "/v1/team/users/"+id, map[string]any{"role": "admin"}, nil)
	eve.at(b).fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	if s := home.at(b).session(); s.User.Role != "admin" {
		t.Errorf("the session with the password: %+v", s)
	}
	if u := eve.goes(b, startAt+"/"); at(b, u) != "/signin/connect" {
		t.Errorf("%s", u)
	}
	eve.at(b).ok("POST", "/v1/peers/main/confirm", map[string]any{"password": password}, nil)
	if s := eve.at(b).session(); s.User.Role != "admin" || !s.ThroughMain || s.MustConfirm {
		t.Errorf("%+v", s)
	}
	b.set("peers.signin.admins", "never")
	eve.at(b).fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	home.at(b).ok("GET", "/v1/session", nil, nil)
}

// TestStartRedirect: the start address leads nowhere outside this instance, for whoever is signed in and for
// whoever comes all the way through the main one.
func TestStartRedirect(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	follow(t, b, bob, a, ada)
	newBrowser().signsIn(a, "ada@example.com").connects(b, "ada@example.com")
	b.set("peers.signin.admins", "allow")
	in, through := newBrowser().signsIn(b, "ada@example.com"), newBrowser().signsIn(a, "ada@example.com")
	for _, to := range []string{"//evil.test", `/\evil.test`, "/\t/evil.test", "/\n/evil.test", "https://evil.test/", "evil.test", "javascript:alert(1)", "", "/%2F/evil.test/../x", `/x\..\..\\evil.test`} {
		for name, p := range map[string]*browser{"signed in": in, "through the main one": through} {
			u, err := url.Parse(p.stopsAtHome(b, startAt+url.QueryEscape(to)))
			if err != nil || u.Scheme+"://"+u.Host != b.srv.URL || strings.HasPrefix(u.EscapedPath(), "//") {
				t.Errorf("%s, to %q: %s", name, to, u)
			}
		}
		through.at(b).ok("DELETE", "/v1/session", nil, nil)
	}
	if to := in.sent(t, b.srv.URL+startAt+url.QueryEscape("/projects/x?tab=1#y")); to != b.srv.URL+"/projects/x?tab=1#y" {
		t.Errorf("an ordinary path: %s", to)
	}
}

// stopsAtHome is the last address the browser is sent to when it opens path on h.
func (b *browser) stopsAtHome(h *harness, path string) string {
	h.t.Helper()
	last, now := "", h.srv.URL+path
	for now != "" && (last == "" || strings.Contains(now, "/v1/")) {
		last, now = now, b.sent(h.t, now)
	}
	if now != "" {
		return now
	}
	return last
}

// TestNobodyConnectsYou: a page of the main instance uses the browser of somebody who is signed in here. Their
// account is not connected by that, nor are they signed in as somebody else.
func TestNobodyConnectsYou(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	follow(t, b, bob, a, ada)
	a.user(ada, "evil@example.com", "user")
	b.user(bob, "kate@b.example", "user")
	kate, evil := newBrowser().signsIn(b, "kate@b.example"), newBrowser().signsIn(a, "evil@example.com")
	alone := func(what string) {
		t.Helper()
		if s := kate.at(b).session(); s.User.Email != "kate@b.example" || s.ThroughMain || bob.mainView().Connected != 0 {
			t.Errorf("%s: %+v, %d connected", what, s, bob.mainView().Connected)
		}
	}
	kate.goes(b, "/v1/sso/main/start?link=true")
	alone("the link that connects other providers")

	back := evil.stops(b, startAt+"/", b.srv.URL+"/v1/sso/main/callback")
	if u := kate.goes(b, at(b, back)); u.Path != "/signin" || u.Query().Get("sso_error") == "" {
		t.Errorf("a finished sign-in that was handed to Kate: %s", u)
	}
	alone("a finished sign-in")

	kate.signsIn(a, "evil@example.com") // over there this browser is somebody else, unnoticed
	kate.goes(b, startAt+"/")
	alone("signed in as another one over there")
	kate.at(b).fails(http.StatusGone, "arrival_gone", "GET", "/v1/peers/main/confirm", nil)

	kate.at(b).ok("DELETE", "/v1/session", nil, nil)
	if u := kate.goes(b, startAt+"/"); at(b, u) != "/signin/connect" { // now it is a real arrival, of the other one
		t.Fatalf("%s", u)
	}
	form := map[string]any{"email": "kate@b.example", "password": password}
	kate.at(b).fails(http.StatusForbidden, "cross_origin", "POST", "/v1/peers/main/confirm", form, "Origin: "+a.srv.URL, "Sec-Fetch-Site: cross-site")
	kate.at(b).fails(http.StatusForbidden, "cross_origin", "POST", "/v1/peers/main/confirm", form, "Origin: http://127.0.0.1:1", "Sec-Fetch-Site: same-site")
	kate.at(b).fails(http.StatusUnprocessableEntity, "prove_first", "POST", "/v1/peers/main/confirm", map[string]any{})
	if n := bob.mainView().Connected; n != 0 {
		t.Errorf("%d connected", n)
	}
}

// TestUncheckedAddress: with peers.signin.create_accounts somebody who comes through the main instance makes an
// account here. Admins see that nobody checked its address, a cut-off says that it stays, and an admin who
// asked that person says that it was them.
func TestUncheckedAddress(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	follow(t, b, bob, a, ada)
	b.set("peers.signin.create_accounts", true)
	a.user(ada, "eve@example.com", "user")
	eve := newBrowser().signsIn(a, "eve@example.com")
	eve.goes(b, startAt+"/")
	eve.at(b).ok("POST", "/v1/peers/main/confirm", map[string]any{"create": true, "password": password}, nil)
	type account struct {
		ID, Email        string
		AddressUnchecked bool
	}
	unchecked := func() (out []account) {
		t.Helper()
		var l struct{ Items []account }
		bob.ok("GET", "/v1/team/users", nil, &l)
		for _, u := range l.Items {
			if u.AddressUnchecked {
				out = append(out, u)
			}
		}
		return out
	}
	l := unchecked()
	if len(l) != 1 || l[0].Email != "eve@example.com" {
		t.Fatalf("%+v", l)
	}
	if p := bob.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", "/v1/peers/main/cut-off", nil); !strings.Contains(p.Detail, "passwords stay, also 1 account that somebody made that way and whose address nobody checked.") {
		t.Errorf("%s", p.Detail)
	}
	bob.ok("PATCH", "/v1/team/users/"+l[0].ID, map[string]any{"addressChecked": true}, nil)
	if l := unchecked(); len(l) != 0 {
		t.Errorf("%+v", l)
	}
	if l := bob.audited("action=user.address_checked"); len(l) != 1 {
		t.Errorf("%+v", l)
	}
}

// closes waits until the server ends conn, though nobody pushes anything to it.
func closes(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != -1 {
			return
		} else if err != nil {
			t.Fatalf("the open socket goes on: %v", err)
		}
	}
}

// TestCutOffOnHost: kild peers main cut-off is another process. What is open on the server that runs beside it
// ends all the same, also when nothing is looked at again by itself, and the admins hear of it.
func TestCutOffOnHost(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	b.set("live.auth.recheck", 0)
	ada.ok("PATCH", "/v1/instance", map[string]string{"name": "Frankfurt"}, nil)
	follow(t, b, bob, a, ada)
	a.user(ada, "eve@example.com", "user")
	b.user(bob, "eve.m@b.example", "user")
	eve := newBrowser().signsIn(a, "eve@example.com")
	eve.connects(b, "eve.m@b.example")
	live := eve.at(b).dial()
	// A call over MCP that waits for a machine whose image takes minutes.
	bob.ok("POST", "/v1/components", map[string]any{"component": "c/fake", "name": "Slow", "isDefault": true, "config": map[string]any{"pullSeconds": 600}}, nil)
	env := eve.at(b).project("mine").Environment.ID
	said := make(chan string, 1)
	go func() {
		said <- eve.at(b).mcp("tools=operations&groups=all", "create-sandbox", map[string]any{"id": env})
	}()
	eventually(t, "the call to wait", func() bool {
		var l struct{ Items []struct{ State string } }
		bob.ok("GET", "/v1/environments/"+env+"/sandboxes", nil, &l)
		return len(l.Items) == 1
	})
	if end, err := sso.CutOffMain(context.Background(), b.st, nil, nil, time.Now()); err != nil || end.Sessions != 1 {
		t.Fatalf("%+v %v", end, err)
	}
	closes(t, live.conn)
	select {
	case <-said:
	case <-time.After(15 * time.Second): // the client gives up after 20
		t.Error("the call over MCP goes on")
	}
	eventually(t, "the admins to hear it", func() bool { return bob.told("Frankfurt was cut off") })
}

// TestCutOff: one act ends everything that came through the main instance, and nothing else.
func TestCutOff(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	ada.ok("PATCH", "/v1/instance", map[string]string{"name": "Frankfurt"}, nil)
	onA := follow(t, b, bob, a, ada)
	a.user(ada, "eve@example.com", "user")
	a.user(ada, "dan@example.com", "user")
	b.user(bob, "eve.m@b.example", "user")
	in := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	token := func(c *client) (id, secret string) {
		t.Helper()
		var tok struct {
			Token  struct{ ID string }
			Secret string
		}
		c.ok("POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "laptop", "expiresAt": in}, &tok)
		return tok.Token.ID, tok.Secret
	}
	cli := func(c *client) string { // a CLI that asks, and c allows it
		t.Helper()
		var d struct {
			DeviceCode string `json:"device_code"`
			UserCode   string `json:"user_code"`
		}
		b.client().ok("POST", "/v1/auth/device", map[string]any{"client_id": "kild-cli", "client_name": "kild", "hostname": "laptop"}, &d)
		c.ok("POST", "/v1/auth/device/"+d.UserCode+"/approve", map[string]any{}, nil)
		return d.DeviceCode
	}

	// What stays: a session with the password, and a token made in it.
	home := newBrowser().signsIn(b, "eve.m@b.example")
	_, own := token(home.at(b))
	// What goes.
	eve := newBrowser().signsIn(a, "eve@example.com")
	eve.connects(b, "eve.m@b.example")
	first, made := token(eve.at(b))
	var again struct{ Secret string }
	b.bearer(made).ok("POST", "/v1/me/tokens/"+first+"/rotate", map[string]any{"graceSeconds": 0}, &again) // renewed by itself
	_, next := token(b.bearer(again.Secret))                                                               // and made by it
	waiting := cli(eve.at(b))
	page := signInAt(t, a, ada, onA, eve.at(b), nil) // a's Instances page reads here as Eve
	live := eve.at(b).dial()
	late := newBrowser().signsIn(a, "eve@example.com")
	back := late.stops(b, startAt+"/", b.srv.URL+"/v1/sso/main/callback") // on the way
	dan := newBrowser().signsIn(a, "dan@example.com")
	dan.goes(b, startAt+"/") // has yet to say who they are here
	for _, s := range []string{own, again.Secret, next} {
		b.bearer(s).ok("GET", "/v1/session", nil, nil)
	}
	b.bearer(page.Token).ok("GET", "/v1/instance", nil, nil)

	v := bob.mainView()
	if v.Sessions != 1 || v.Made != 2 || v.Accesses != 1 { // the first token went when it was renewed
		t.Errorf("%+v", v)
	}
	if p := bob.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", "/v1/peers/main/cut-off", nil); !strings.Contains(p.Detail, "This ends 1 session, 2 access tokens, terminal links and tunnels made in them and 1 access of other instances' pages.") {
		t.Errorf("%s", p.Detail)
	}
	eve.at(b).fails(http.StatusForbidden, "admin_only", "POST", "/v1/peers/main/cut-off?confirm=true", nil)
	bob.ok("POST", "/v1/peers/main/cut-off?confirm=true", nil, &v)
	if v.State != "cut_off" || v.End == nil || v.End.Sessions != 1 || v.End.Made != 2 || v.End.SignIns != 1 || v.End.Accesses != 1 || v.End.By != "Ada" || v.Sessions+v.Made+v.Accesses != 0 {
		t.Errorf("%+v %+v", v, v.End)
	}
	eve.at(b).fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	for name, s := range map[string]string{"renewed": again.Secret, "made by it": next, "the page's": page.Token} {
		if res := b.bearer(s).do("GET", "/v1/instance", nil, nil); res.StatusCode != http.StatusUnauthorized {
			t.Errorf("the token %s still opens %d", name, res.StatusCode)
		}
	}
	if code, body, _ := postForm(t, b, url.Values{"grant_type": {tokens.GrantDeviceCode}, "device_code": {waiting}, "client_id": {"kild-cli"}}); code == http.StatusOK {
		t.Errorf("the CLI that was allowed in such a session gets %v", body)
	}
	closes(t, live.conn)
	if u := late.goes(b, at(b, back)); u.Path != "/signin" || u.Query().Get("sso_error") == "" {
		t.Errorf("who was on the way: %s", u)
	}
	dan.at(b).fails(http.StatusGone, "arrival_gone", "POST", "/v1/peers/main/confirm", map[string]any{"email": "eve.m@b.example", "password": password})
	home.at(b).ok("GET", "/v1/session", nil, nil)
	b.bearer(own).ok("GET", "/v1/session", nil, nil)
	bob.ok("GET", "/v1/session", nil, nil)

	// It does not come back by itself, and not to the same people.
	if u := eve.goes(b, startAt+"/"); u.Path != "/signin" {
		t.Errorf("%s", u)
	}
	bob.fails(http.StatusConflict, "needs_setup_code", "PUT", "/v1/peers/main", map[string]any{})
	follow(t, b, bob, a, ada)
	if v = bob.mainView(); v.State != "on" || v.Connected != 0 {
		t.Errorf("%+v", v)
	}
	if u := eve.goes(b, startAt+"/"); at(b, u) != "/signin/connect" {
		t.Errorf("%s", u)
	}
	b.bearer(again.Secret).fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)

	// The log has what these sessions left in it, and who ended them.
	var acts []string
	for _, e := range bob.audited("actorKind=main") {
		acts = append(acts, e.Action)
	}
	for _, want := range []string{"auth.sso_signed_in", "token.created"} {
		if !slices.Contains(acts, want) {
			t.Errorf("%s is not among what came through the main instance: %v", want, acts)
		}
	}
	if l := bob.audited("action=peer.signin.cut_off"); len(l) != 1 || l[0].ActorKind != "user" {
		t.Errorf("%+v", l)
	}
	eventually(t, "the admins to hear it", func() bool { return bob.told("Frankfurt was cut off") })
}

// harmless are the operations that look like a way in and are none that lasts, by why.
var harmless = map[string]string{
	"asks for the password of this instance itself": "reveal-recovery-key rotate-master-key change-password",
	"only the recovery key opens what it makes":     "create-instance-export",
	"for whoever is not signed in, and it asks for its own proof": "sign-in setup accept-invite start-device-authorization exchange-token join-terminal " +
		"probe-results source-webhook call-workflow-webhook connect-heartbeat setup-apply-components confirm-main-sign-in sign-in-register sign-in-token main-signed-out ping-cron-monitor-signal automation-incoming request-password-link use-password-link",
	"asks for it itself (below)":                     "upload-component-package iac-apply",
	"ends the session":                               "sign-out",
	"somebody who is signed in over there allows it": "link-peer add-peer add-peer-probe watch-peer",
	"ends with the session":                          "claim-terminal-guest exec-resource exec-sandbox exec-sandbox-stream run-superuser-command open-vm-display",
	"runs once and comes to its end, and what it leaves is code in the project": "run-automation create-coding-task send-coding-message drop-coding-message stop-coding-task propose-coding-task release-coding-task run-devbox-prebuild",
	"the assistant cannot be asked for one of lastingOps":                       "approve-assistant-action",
	"lets a coding sandbox out to a host, as set-setting may, and nobody in":    "answer-coding-access",
	"opens one app, not Kild": "create-share extend-share create-access-token set-service-access-password set-instance-access-default set-workspace-access-default " +
		"set-project-access-default create-maintenance-bypass-link create-tcp-address update-tcp-address expose-sandbox-port sign-out-all " +
		"list-shares list-sandbox-ports open-tcp-address",
	"opens a project's data, which the session reads and writes as it is": "create-bucket-key rotate-bucket-keys presign-bucket-object set-bucket-access connect-resources " +
		"create-compat-key rotate-compat-key reveal-compat rotate-kv-tokens rotate-queue-resource-tokens rotate-gate-keys expire-kv-key import-kv " +
		"kv-connection queue-resource-connection get-superuser list-environment-secrets get-document put-document get-history-point list-revisions " +
		"set-variable-rotation iac-put-shared-variable iac-delete-shared-variable get-webhook-delivery list-resource-cron-monitors " +
		"rotate-workflow-token list-workflows list-workflow-runs get-workflow-run get-workflow-step",
	"runs the project's own code, as a deployment does": "start-workflow send-workflow-event refresh-workflows pause-workflows resume-workflows bulk-workflow-runs " +
		"cancel-workflow-run pause-workflow-run resume-workflow-run retry-workflow-run rerun-workflow-run move-workflow-run",
	"signs what Kild sends out, or lets something in to one project": "create-webhook update-webhook rotate-webhook-secret reveal-webhook-secret redeliver-webhook-delivery resend-failed-webhook-deliveries resume-webhook " +
		"create-monitor update-monitor rotate-cron-ping-url create-capture-url rotate-capture-url " +
		"set-workflow-webhook-secret reveal-workflow-webhook-secret renew-workflow-webhook-address " + // it starts one workflow
		"create-project-notification-channel update-project-notification-channel " +
		"create-probe update-probe list-monitors get-monitor get-cron-monitor project-alerts",
	"opens something else for Kild":                        "create-deploy-key add-registry-login edit-registry-login connect-registry-github move-old-registry-logins",
	"a public key that can only add errors to one service": "get-errors-key set-errors-key",
	"its secret is never answered": "put-instance-challenge-provider put-workspace-challenge-provider put-project-challenge-provider " +
		"get-instance-challenge-provider get-workspace-challenge-provider get-project-challenge-provider",
	"shown once, when it was made": "get-node-join-token list-nodes list-probes get-peer list-peers",
	"gives no person and no machine any right": "approve-change-request approve-preview confirm-recovery-key-saved rotate-ssh-host-key rotate-variable restore-history set-default-component " +
		"plan-time-travel start-time-travel switch-time-travel undo-time-travel " + // the token of a plan starts this one run, for whoever may do that without it too
		"install-component-requirement add-missing-components control-component crash-component set-component-grants create-component install-component-index-entry pin-component-index-entry " +
		"rescan-component-packages refresh-component-index share-resource-logs preview-cache-cleanup share-build-cache set-ai-user-limit stop-sign-in rename-token rename-peer rename-component " +
		"match-nodes update-node-settings update-node-join-token update-node cordon-node uncordon-node drain-node prune-node-images " +
		"list-port-servers switch-port-server stop-devbox set-devbox-prebuilds create-sandbox snapshot-sandbox pause-sandbox resume-sandbox hold-sandbox release-sandbox run-sandbox-forever stop-running-sandbox-forever keep-sandbox-alive add-sandbox-time set-sandbox-timeout set-sandbox-pool " +
		"put-sleep-schedule iac-plan iac-put-resource iac-patch-resource iac-delete-resource iac-forget-managed",
}

var (
	wayInID    = regexp.MustCompile(`token|key|secret|invite|share|connect|link|login|sso|sign|member|user|password|credential|access|session|trust|join|terminal|ssh|peer|main-instance|rotate|reveal|presign|device|guest|bypass|address|probe|exec|approve|component|webhook|channel|setup|instance-export|node|automation|schedule|coding|devbox|sandbox|iac-|display`)
	takesAway  = regexp.MustCompile(`^(delete|remove|revoke|unlink|deny|end|unexpose|cancel|abort|pause|check|test|look|inspect|discover|preview)-`)
	secretProp = regexp.MustCompile(`^(?i)(.*token|.*secret|.*password)$`)
)

// TestNoLastingAccess: nothing that opens this Kild after the cut-off can be made in a session that came
// through the main instance, unless this instance's password was entered in it. It goes through every
// operation there is, by name and by what it answers. If it fails for an operation you have added: when that
// gives a person or a machine a way in that outlives the session, put it in lastingOps, otherwise say here
// why it is harmless.
func TestNoLastingAccess(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	follow(t, b, bob, a, ada)
	b.set("peers.signin.admins", "allow") // an admin who is let in without the password
	a.user(ada, "boss@example.com", "user")
	newBrowser().signsIn(a, "boss@example.com").connects(b, "ada@example.com")
	person := newBrowser().signsIn(a, "boss@example.com")
	person.goes(b, startAt+"/")
	me := person.at(b)
	if s := me.session(); s.User.Role != "owner" || !s.ThroughMain || !s.MustConfirm {
		t.Fatalf("%+v", s)
	}

	type schema struct {
		Ref                  string `json:"$ref"`
		Type                 any
		Properties           map[string]json.RawMessage
		Items                json.RawMessage
		AdditionalProperties json.RawMessage
	}
	var spec struct {
		Paths map[string]map[string]struct {
			OperationID string
			Responses   map[string]struct {
				Content map[string]struct{ Schema json.RawMessage }
			}
		}
		Components struct{ Schemas map[string]json.RawMessage }
	}
	bob.ok("GET", "/v1/openapi.json", nil, &spec)
	var secretIn func(raw json.RawMessage, seen []string) bool
	secretIn = func(raw json.RawMessage, seen []string) bool {
		var s schema
		if json.Unmarshal(raw, &s) != nil {
			return false // additionalProperties: false
		}
		if name := strings.TrimPrefix(s.Ref, "#/components/schemas/"); name != "" {
			return !slices.Contains(seen, name) && secretIn(spec.Components.Schemas[name], append(slices.Clip(seen), name))
		}
		for name, p := range s.Properties {
			var of schema
			_ = json.Unmarshal(p, &of)
			if secretProp.MatchString(name) && of.Type == "string" || secretIn(p, seen) {
				return true
			}
		}
		return secretIn(s.Items, seen) || secretIn(s.AdditionalProperties, seen)
	}

	why := map[string]string{}
	for reason, ids := range harmless {
		for _, id := range strings.Fields(ids) {
			if why[id] != "" {
				t.Errorf("%s is harmless twice", id)
			}
			why[id] = reason
		}
	}
	asks := api.LastingOps()
	where := map[string][2]string{}
	for path, ops := range spec.Paths {
		for method, op := range ops {
			id := op.OperationID
			where[id] = [2]string{strings.ToUpper(method), regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(path, "x")}
			answers := false
			for code, res := range op.Responses {
				for _, c := range res.Content {
					answers = answers || strings.HasPrefix(code, "2") && secretIn(c.Schema, nil)
				}
			}
			looks := answers || method != "get" && wayInID.MatchString(id)
			switch {
			case asks[id] && why[id] != "":
				t.Errorf("%s is in lastingOps and called harmless", id)
			case looks && !asks[id] && why[id] == "" && !takesAway.MatchString(id):
				t.Errorf("%s (%s %s) looks like a way in: is it one that stays?", id, where[id][0], where[id][1])
			}
			if asks[id] && b.api.AssistantMay(id) {
				t.Errorf("the assistant may run %s, and its clicks are not asked for the password", id)
			}
		}
	}
	for _, id := range slices.Concat(slices.Collect(maps.Keys(why)), slices.Collect(maps.Keys(asks))) {
		if where[id][0] == "" {
			t.Errorf("there is no operation %s", id)
		}
	}
	if t.Failed() {
		return
	}

	// Each of them asks, whatever else is wrong with the call, and so do the ones that are no operation of
	// their own. Afterwards none does.
	calls := map[string]func() (int, string){}
	for id := range asks {
		calls[id] = func() (int, string) {
			var p struct{ Code string }
			var body any
			if where[id][0] != "GET" && where[id][0] != "DELETE" {
				body = map[string]any{}
			}
			return probe(me, where[id][0], where[id][1], body, &p), p.Code
		}
	}
	made := bob.project("shop")
	shop := made.Project.ID
	for name, path := range map[string]string{
		"a setting of the whole instance":   "instance/peers.signin.admins",
		"a setting that only admins change": "project/devbox.ide.command?id=" + shop,
		"a project's notes":                 "project/assistant.memory.project?id=" + shop,
		"their own notes":                   "user/assistant.memory.personal",
	} {
		calls[name] = func() (int, string) {
			var p struct{ Code string }
			return me.do("PUT", "/v1/config/"+path, map[string]any{"value": "allow"}, &p).StatusCode, p.Code
		}
	}
	calls["a component's package"] = func() (int, string) {
		var p struct{ Code string }
		return probe(me, "PUT", "/v1/component-packages/x.kpkg", nil, &p), p.Code
	}
	calls["another provider"] = func() (int, string) { // a page, not JSON
		if res := me.do("GET", "/v1/sso/github/start?link=true", nil, nil); res.StatusCode == http.StatusForbidden {
			return res.StatusCode, "confirm_password"
		}
		return http.StatusOK, ""
	}
	base := "/v1/projects/" + shop + "/iac/"
	var file struct{ Content string }
	bob.ok("GET", base+"pull", nil, &file)
	file.Content += "automations:\n  Stay:\n    environment: production\n    triggers: [{ type: incoming }]\n    prompt: Do it.\n    workspace: { repository: acme/docs }\n    budgetUsd: 5\n"
	calls["an automation in a project file"] = func() (int, string) { // the key is the same after the password: that answer is not kept for it
		var p struct{ Code string }
		return me.do("POST", base+"apply", map[string]any{"content": file.Content, "hash": "x"}, &p, "Idempotency-Key: file").StatusCode, p.Code
	}
	overMCP := "tools=operations&groups=all&project=" + shop // to one project, which makes a credential of its own
	calls["an MCP connection to one project"] = func() (int, string) {
		if said := me.mcp(overMCP, "schedule-changes", map[string]any{"id": "x"}); strings.Contains(said, "(confirm_password)") {
			return http.StatusForbidden, "confirm_password"
		}
		return http.StatusOK, ""
	}
	for name, call := range calls {
		if status, code := call(); status != http.StatusForbidden || code != "confirm_password" {
			t.Errorf("%s: %d %s", name, status, code)
		}
	}
	// What it may do leaves a line with the way they came.
	me.ok("PUT", "/v1/config/project/issues.project?id="+shop, map[string]any{"value": false}, nil)
	me.ok("DELETE", "/v1/config/project/issues.project?id="+shop, nil, nil)
	me.ok("POST", "/v1/projects/"+shop+"/webhooks", map[string]any{"name": "mine", "url": "https://hooks.example.com/x", "events": []string{"*"}}, nil)
	me.ok("POST", "/v1/projects/"+shop+"/notification-channels", map[string]any{"name": "mine", "type": "inapp"}, nil)
	written := func(workspace string, actions ...string) {
		t.Helper()
		for _, act := range actions {
			if l := bob.audited("actorKind=main&workspaceId=" + workspace + "&action=" + act); len(l) != 1 {
				t.Errorf("%s: %+v", act, l)
			}
		}
	}
	written(made.Project.WorkspaceID, "setting.changed", "setting.reset", "webhook.created", "notify.channel_created") // where the workspace's admins look
	token := map[string]any{"type": "pat", "name": "once", "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	once := func() int { return me.do("POST", "/v1/me/tokens", token, nil, "Idempotency-Key: once").StatusCode }
	if status := once(); status != http.StatusForbidden {
		t.Errorf("a token: %d", status)
	}
	me.ok("POST", "/v1/peers/main/confirm", map[string]any{"again": true, "password": password}, nil)
	if status := once(); status != http.StatusCreated {
		t.Errorf("the same request after the password: %d", status)
	}
	delete(calls, "switch-off-main-instance") // would do it: TestSwitchOffOwnSession
	for name, call := range calls {
		if status, code := call(); code == "confirm_password" || status == http.StatusUnauthorized {
			t.Errorf("%s, with the password: %d %s", name, status, code)
		}
	}
	// What stays after a cut-off is in the log too: that is where the guide sends whoever looks for it.
	me.stageService(made.Environment.ID, "web")
	me.mcp(overMCP, "schedule-changes", map[string]any{"id": made.Environment.ID, "applyAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	written("", "setting.changed&target=assistant.memory.personal", "environment.changes_scheduled")
	if l := ada.audited("action=user.created"); len(l) != 1 {
		t.Errorf("the account that Ada made: %+v", l)
	}
}

// TestDevboxAsksFirst: a dev box is its owner's own machine, with the key to their git token in it, and what
// is put there stays through a cut-off and a rebuild. So a session that came through the main instance looks
// at theirs and stops it, and does nothing else before this instance's password was entered in it.
func TestDevboxAsksFirst(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	b.fakes()
	follow(t, b, bob, a, ada)
	b.set("peers.signin.admins", "allow")
	a.user(ada, "boss@example.com", "user")
	newBrowser().signsIn(a, "boss@example.com").connects(b, "ada@example.com")
	person := newBrowser().signsIn(a, "boss@example.com")
	person.goes(b, startAt+"/")
	me := person.at(b)

	all := "/v1/projects/" + bob.project("own machines").Project.ID + "/devboxes"
	var box devboxView
	bob.ok("POST", all, map[string]any{"repository": "acme/web"}, &box)
	box = bob.waitDevbox(box.ID)
	its, sb := "/v1/devboxes/"+box.ID, "/v1/sandboxes/"+box.SandboxID
	command := map[string]any{"command": "cat /workspaces/.kild/token"}
	bob.ok("POST", sb+"/ports", map[string]any{"port": 3000}, nil)
	shows := func(c *client, path string) bool {
		_, body := c.raw("GET", path, nil)
		return strings.Contains(string(body), "kild_token") || strings.Contains(string(body), "accessToken")
	}
	if !shows(bob, sb+"/ports") {
		t.Fatal("there is no key to hide")
	}
	for _, path := range []string{its, sb, sb + "/ports"} {
		if shows(me, path) {
			t.Errorf("%s has the key to the dev box", path)
		}
	}
	opens := map[string]func() string{
		"making one":     func() string { return refusal(me, "POST", all, map[string]any{"repository": "acme/web"}) },
		"rebuilding it":  func() string { return refusal(me, "POST", its+"/rebuild", nil) },
		"a command":      func() string { return refusal(me, "POST", sb+"/exec", command) },
		"a long command": func() string { return refusal(me, "POST", sb+"/exec/stream", command) },
		"its files":      func() string { return refusal(me, "GET", "/v1/resources/"+box.SandboxID+"/fs?path=/", nil) },
		"a port":         func() string { return refusal(me, "POST", sb+"/ports", map[string]any{"port": 3001}) },
		"a terminal": func() string {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var m shellMsg
			_, raw, err := me.sandboxSocket(box.SandboxID).Read(ctx)
			if err != nil || json.Unmarshal(raw, &m) != nil {
				t.Errorf("%v %s", err, raw)
			}
			return m.ErrorCode
		},
		"the assistant": func() string {
			r, _ := http.NewRequest("POST", b.srv.URL+"/v1/assistant/chat", nil)
			for _, k := range me.hc.Jar.Cookies(r.URL) {
				r.AddCookie(k)
			}
			args, _ := json.Marshal(map[string]any{"id": box.SandboxID, "command": command["command"]})
			if strings.HasPrefix(b.api.AssistantRuns(r, "exec-sandbox", string(args)), "Failed with HTTP 403 (confirm_password)") { // web/src/peers/signin/again.ts reads this
				return "confirm_password"
			}
			return ""
		},
	}
	for name, open := range opens {
		if got := open(); got != "confirm_password" {
			t.Errorf("%s: %q", name, got)
		}
	}
	me.ok("POST", its+"/stop", nil, nil)
	me.fails(http.StatusForbidden, "confirm_password", "POST", its+"/start", nil)

	me.ok("POST", "/v1/peers/main/confirm", map[string]any{"again": true, "password": password}, nil)
	me.ok("POST", its+"/start", nil, nil)
	me.waitDevbox(box.ID)
	if !shows(me, sb+"/ports") {
		t.Error("with the password the key is still missing")
	}
	delete(opens, "making one") // devbox.user.max_running
	delete(opens, "rebuilding it")
	for name, open := range opens {
		if got := open(); got != "" {
			t.Errorf("%s, with the password: %q", name, got)
		}
	}
	// A snapshot of it would hand all that to everybody who may edit there, so not even its owner makes one.
	bob.fails(http.StatusConflict, "devbox", "POST", sb+"/snapshots", map[string]any{})
}

// refusal is the code of the problem that a request is answered with, "" when it worked.
func refusal(c *client, method, path string, body any) string {
	c.h.t.Helper()
	var p struct{ Code string }
	if res := c.do(method, path, body, nil); res.StatusCode >= 300 {
		_ = json.NewDecoder(res.Body).Decode(&p)
		return cmp.Or(p.Code, res.Status)
	}
	return ""
}
