package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/store"
)

func peerHarness(t *testing.T, opts ...func(*api.Options)) (*harness, *client) {
	h := newHarness(t, opts...)
	h.api.Peers().Loopback = true
	h.set("auth.cli.poll_interval", 1000)
	h.set("auth.cli.max_pending_per_address", 100)
	return h, h.setupOwner()
}

func (h *harness) set(key string, v any) {
	h.t.Helper()
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""); err != nil {
		h.t.Fatal(key, err)
	}
}

type peerView struct {
	Peer struct {
		ID, InstanceID, Name, URL, Version string
		Watch                              bool
		State                              struct {
			Up, Down      bool
			Code, Problem string
		}
	}
	Access struct {
		SignedIn bool
		As       string
		Scopes   []string
		Origin   string
	}
}

type peerToken struct {
	URL, InstanceID, Token string
	Scopes                 []string
}

// signInAt links me (on a) to b, where person allows it with scopes (nil: what is asked for).
func signInAt(t *testing.T, a *harness, me *client, peer string, person *client, scopes []string) peerToken {
	t.Helper()
	var l struct{ State, Code, URL, Problem string }
	me.ok("POST", "/v1/peers/"+peer+"/link", nil, &l, "Origin: "+a.srv.URL)
	if !strings.HasPrefix(l.URL, person.h.srv.URL+"/cli/authorize?code=") || l.State != "waiting" {
		t.Fatalf("%+v", l)
	}
	var v struct {
		PeerOrigin, PeerAddress string
		Scopes                  []string
	}
	person.ok("GET", "/v1/auth/device/"+l.Code, nil, &v)
	if v.PeerOrigin != a.srv.URL || v.PeerAddress != person.h.srv.URL || !slices.Equal(v.Scopes, []string{"instance:read", "project:read"}) {
		t.Fatalf("the approval page is told %+v", v)
	}
	if !askedAt(a, person.h.srv.URL, l.Code) {
		t.Fatal("the approval page hears that nobody started it")
	}
	if scopes == nil {
		scopes = v.Scopes
	}
	person.ok("POST", "/v1/auth/device/"+l.Code+"/approve", map[string]any{"scopes": scopes}, nil)
	for end := time.Now().Add(15 * time.Second); l.State == "waiting"; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still waiting")
		}
		me.ok("GET", "/v1/peers/"+peer+"/link", nil, &l)
	}
	if l.State != "done" {
		t.Fatalf("%+v", l)
	}
	var tok peerToken
	if res := me.do("GET", "/v1/peers/"+peer+"/token", nil, &tok); res.Header.Get("Cache-Control") != "no-store" || tok.Token == "" {
		t.Fatalf("%d %v", res.StatusCode, res.Header)
	}
	return tok
}

// askedAt is what the approval page at origin is told by home, the address the sign-in claims to come from.
func askedAt(home *harness, origin, code string) bool {
	home.t.Helper()
	var out struct{ Asked bool }
	res := home.from(origin, "").do("GET", "/v1/peers/asked?code="+url.QueryEscape(code), nil, &out)
	if res.StatusCode != http.StatusOK || corsOf(res) != "*" || res.Header.Get("Access-Control-Allow-Credentials") != "" {
		home.t.Fatalf("%d %v", res.StatusCode, res.Header)
	}
	return out.Asked
}

func addPeer(me *client, b *harness) peerView {
	var v peerView
	me.ok("POST", "/v1/peers", map[string]string{"address": b.srv.URL + "/projects"}, &v)
	return v
}

// from is a browser on the page of another Kild at origin.
func (h *harness) from(origin, token string) *client {
	c := h.client()
	c.hdr.Set("Origin", origin)
	c.hdr.Set("Sec-Fetch-Site", "cross-site")
	if token != "" {
		c.hdr.Set("Authorization", "Bearer "+token)
	}
	return c
}

func (h *harness) firing(projectID, name string) {
	h.t.Helper()
	now := time.Now().UTC()
	m := &monitors.Monitor{ID: "mon_" + strings.ToLower(name), ProjectID: projectID, Name: name, Kind: "logs", Enabled: true, CreatedAt: now}
	for kind, v := range map[string]any{monitors.KindMonitor: m, monitors.KindState: monitors.AlertState{State: monitors.StateFiring, Since: now, FiredAt: now, Message: "12 errors"}} {
		b, _ := json.Marshal(v)
		if err := h.st.PutRecord(context.Background(), &store.Record{Kind: kind, ID: m.ID, Scope: "project", ScopeID: projectID, Data: b}); err != nil {
			h.t.Fatal(err)
		}
	}
}

// TestPeersBothWays: three instances. A adds B and C, B adds A; everybody signs in themselves and
// sees on the other instance what they may see there, and no more.
func TestPeersBothWays(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	c, _ := peerHarness(t)
	shop, plans := bob.project("shop"), bob.project("secret plans")
	bob.stageService(shop.Environment.ID, "web")
	bob.ok("POST", "/v1/environments/"+shop.Environment.ID+"/changeset/apply", map[string]any{"deploy": false}, nil)
	b.firing(shop.Project.ID, "Errors")
	b.firing(plans.Project.ID, "Plans")
	guest := b.user(bob, "guest@example.com", "user")
	bob.ok("PATCH", "/v1/instance", map[string]string{"name": " Frank  furt "}, nil)

	pb, pc := addPeer(ada, b), addPeer(ada, c)
	if pb.Peer.URL != b.srv.URL || pb.Peer.Version != "test" || pb.Access.SignedIn || !pc.Peer.State.Up {
		t.Errorf("%+v", pb)
	}
	back := addPeer(bob, a) // a circle is fine: nobody asks on behalf of another
	signInAt(t, b, bob, back.Peer.ID, ada, nil)

	asOwner := signInAt(t, a, ada, pb.Peer.ID, bob, nil)
	eve := a.user(ada, "eve@example.com", "admin")
	asGuest := signInAt(t, a, eve, pb.Peer.ID, guest, nil)
	if asOwner.InstanceID != pb.Peer.InstanceID || asOwner.Token == asGuest.Token {
		t.Errorf("%+v %+v", asOwner, asGuest)
	}
	type alerts struct {
		Items              []struct{ Name, ProjectName string }
		Projects, Services int
	}
	type info struct {
		ID, Name, Version, Architecture string
		Admin, MayUpdate                bool
		Update                          *struct{ Available bool }
	}
	var x alerts
	var in info
	owner, limited := b.from(a.srv.URL, asOwner.Token), b.from(a.srv.URL, asGuest.Token)
	owner.ok("GET", "/v1/instance/alerts", nil, &x)
	if len(x.Items) != 2 || x.Projects != 2 || x.Services != 1 {
		t.Errorf("the owner sees %+v", x)
	}
	owner.ok("GET", "/v1/instance", nil, &in)
	if in.Name != "Frank furt" || !in.Admin || in.MayUpdate || in.Update == nil || in.ID != pb.Peer.InstanceID {
		t.Errorf("%+v", in)
	}
	x, in = alerts{}, info{}
	limited.ok("GET", "/v1/instance/alerts", nil, &x)
	limited.ok("GET", "/v1/instance", nil, &in)
	if len(x.Items) != 0 || x.Projects != 0 || in.Admin || in.Update != nil {
		t.Errorf("the guest sees %+v %+v", x, in)
	}
	var found struct{ Items []struct{ Kind, Name string } }
	owner.ok("GET", "/v1/instance/search?q=WE", nil, &found)
	if len(found.Items) != 1 || found.Items[0].Name != "web" || found.Items[0].Kind != "service" {
		t.Errorf("%+v", found)
	}
	limited.ok("GET", "/v1/instance/search?q=shop", nil, &found)
	if len(found.Items) != 0 {
		t.Errorf("the guest finds %+v", found)
	}
	limited.fails(http.StatusForbidden, "admin_only", "GET", "/v1/admin/doctor", nil)

	// The name it calls itself, once somebody signed in; not in the open health answer.
	var list struct {
		Self  info
		Items []peerView
	}
	ada.ok("GET", "/v1/peers", nil, &list)
	if len(list.Items) != 2 || !slices.ContainsFunc(list.Items, func(p peerView) bool { return p.Peer.Name == "Frank furt" && p.Access.As == "ada@example.com" }) {
		t.Errorf("%+v", list.Items)
	}
	var health map[string]string
	b.client().ok("GET", "/v1/health", nil, &health)
	if health["instance"] != in.ID || len(health) != 3 {
		t.Errorf("health tells everybody %v", health)
	}
	// Nobody else's token, and no limited one gets the owner's.
	a.user(ada, "m@example.com", "user").fails(http.StatusForbidden, "admin_only", "GET", "/v1/peers", nil)
	var read struct{ Secret string }
	ada.ok("POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "r", "scopes": []string{"read", "instance:manage"}, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &read)
	a.bearer(read.Secret).fails(http.StatusForbidden, "", "GET", "/v1/peers/"+pb.Peer.ID+"/token", nil)
	a.bearer(read.Secret).fails(http.StatusForbidden, "", "POST", "/v1/peers/"+pb.Peer.ID+"/link", nil)

	// Removing gives the tokens back.
	ada.fails(http.StatusPreconditionRequired, "confirmation_required", "DELETE", "/v1/peers/"+pb.Peer.ID, nil)
	var gone struct{ Left []struct{} }
	ada.ok("DELETE", "/v1/peers/"+pb.Peer.ID+"?confirm="+url.QueryEscape("Frank furt"), nil, &gone)
	if len(gone.Left) != 0 {
		t.Errorf("%+v", gone)
	}
	owner.fails(http.StatusUnauthorized, "", "GET", "/v1/instance", nil)
	limited.fails(http.StatusUnauthorized, "", "GET", "/v1/instance", nil)
}

// TestStolenPeerToken: with a token taken from another Kild one reaches the page's few questions and
// nothing else: no other route, no longer life, no other token, no change.
func TestStolenPeerToken(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	shop := bob.project("shop")
	p := addPeer(ada, b)
	tok := signInAt(t, a, ada, p.Peer.ID, bob, nil)
	thief := b.bearer(tok.Token) // from anywhere, without a browser
	thief.ok("GET", "/v1/instance", nil, nil)
	thief.ok("GET", "/v1/admin/update", nil, nil)
	thief.fails(http.StatusForbidden, "token_limited", "POST", "/v1/admin/update/apply", map[string]any{"confirm": true})
	thief.fails(http.StatusForbidden, "token_limited", "POST", "/v1/admin/update/check", nil)
	thief.ok("GET", "/v1/admin/doctor?group=host", nil, nil) // and not what looks names up in the network
	for _, q := range []string{"", "?group=network", "?group=host&domain=vault.corp.example"} {
		thief.fails(http.StatusForbidden, "peer_token", "GET", "/v1/admin/doctor"+q, nil)
	}

	var spec struct {
		Paths map[string]map[string]json.RawMessage
	}
	bob.ok("GET", "/v1/openapi.json", nil, &spec)
	may := []string{"GET /v1/instance", "GET /v1/instance/alerts", "GET /v1/instance/search", "GET /v1/admin/doctor", "GET /v1/admin/update", "POST /v1/admin/update/check", "POST /v1/admin/update/apply", "GET /v1/health"}
	tried := 0
	for path, ops := range spec.Paths {
		for m := range ops {
			m = strings.ToUpper(m)
			if !slices.Contains([]string{"GET", "PUT", "POST", "PATCH", "DELETE"}, m) || slices.Contains(may, m+" "+path) {
				continue
			}
			real := strings.NewReplacer("{id}", shop.Project.ID).Replace(path)
			for strings.Contains(real, "{") {
				i, j := strings.Index(real, "{"), strings.Index(real, "}")
				real = real[:i] + "x" + real[j+1:]
			}
			var pr struct{ Code string }
			if res := thief.do(m, real, nil, &pr); res.StatusCode != http.StatusForbidden || pr.Code != "peer_token" {
				if !(path == "/mcp" && res.StatusCode == http.StatusUnauthorized) && !open(t, b, m, real) { // open: needs no sign-in at all, so the token is not looked at
					t.Errorf("%s %s answers a stolen token %d %s", m, real, res.StatusCode, pr.Code)
				}
			}
			tried++
		}
	}
	if tried < 300 {
		t.Errorf("only %d operations tried", tried)
	}
	// Its own life: it may renew and revoke itself (that is how it is given back), nobody else.
	var toks []struct{ ID, Source string }
	bob.ok("GET", "/v1/me/tokens", nil, &toks)
	i := slices.IndexFunc(toks, func(x struct{ ID, Source string }) bool { return x.Source == "peer" })
	if i < 0 {
		t.Fatalf("not in the owner's list: %+v", toks)
	}
	var again struct {
		Token  struct{ ExpiresAt time.Time }
		Secret string
	}
	thief.ok("POST", "/v1/me/tokens/"+toks[i].ID+"/rotate", map[string]any{"graceSeconds": 0}, &again)
	b.bearer(again.Secret).fails(http.StatusForbidden, "peer_token", "GET", "/v1/projects", nil) // renewed, still confined
	bob.ok("GET", "/v1/me/tokens", nil, &toks)
	i = slices.IndexFunc(toks, func(x struct{ ID, Source string }) bool { return x.Source == "peer" })
	b.set("peers.token.max_age", 24*3600_000) // the end counts from the sign-in, however often it was renewed
	b.bearer(again.Secret).fails(http.StatusUnprocessableEntity, "", "POST", "/v1/me/tokens/"+toks[i].ID+"/rotate", map[string]any{})
	b.bearer(again.Secret).ok("DELETE", "/v1/me/tokens/"+toks[i].ID, nil, nil)
	b.bearer(again.Secret).fails(http.StatusUnauthorized, "", "GET", "/v1/instance", nil)
	thief.fails(http.StatusUnauthorized, "", "GET", "/v1/instance", nil)
}

// open: the route answers anybody the same way, signed in or not.
func open(t *testing.T, h *harness, method, path string) bool {
	t.Helper()
	res := h.client().do(method, path, nil, nil)
	return res.StatusCode != http.StatusUnauthorized && res.StatusCode != http.StatusForbidden
}

// TestPeerMayUpdate: installing updates is a separate yes, and rolling back is never part of it.
func TestPeerMayUpdate(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	p := addPeer(ada, b)
	tok := signInAt(t, a, ada, p.Peer.ID, bob, []string{"instance:read", "instance:update"})
	c := b.from(a.srv.URL, tok.Token)
	var in struct{ MayUpdate bool }
	if c.ok("GET", "/v1/instance", nil, &in); !in.MayUpdate {
		t.Error("allowed, but it says no")
	}
	c.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", "/v1/admin/update/apply", map[string]any{})
	c.fails(http.StatusConflict, "not_offered", "POST", "/v1/admin/update/apply", map[string]any{"confirm": true, "version": "0.4.1"}) // only the newest, never one of its choosing
	c.fails(http.StatusForbidden, "token_limited", "GET", "/v1/instance/alerts", nil)                                                  // not ticked
	c.fails(http.StatusForbidden, "cross_origin", "POST", "/v1/admin/update/rollback", map[string]any{"confirm": true})
	b.bearer(tok.Token).fails(http.StatusForbidden, "peer_token", "POST", "/v1/admin/update/rollback", map[string]any{"confirm": true})
}

// TestPeerSignIn: what may be asked for, and that saying no shares nothing.
func TestPeerSignIn(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	start := func(scope, origin string) (int, string) {
		res := b.client().do("POST", "/v1/auth/device", map[string]any{"client_id": "kild-peer", "client_name": "Kild", "hostname": "x", "scope": scope, "peer_origin": origin, "peer_address": b.srv.URL}, nil)
		var e struct{ Error string }
		_ = json.NewDecoder(res.Body).Decode(&e)
		return res.StatusCode, e.Error
	}
	if code, e := start("instance:read", "https://a.example"); code != http.StatusOK {
		t.Fatalf("%d %s", code, e)
	}
	for scope, origin := range map[string]string{"": "https://a.example", "read": "https://a.example", "*": "https://a.example", "instance:read project:edit": "https://a.example", "instance:read": "https://a.example/path"} {
		if code, e := start(scope, origin); code < 400 {
			t.Errorf("scope %q for %s is allowed: %d %s", scope, origin, code, e)
		}
	}
	// A home server that was taken over asks for updates as well: the approval page is not told, so nothing is ticked.
	var d struct {
		UserCode string `json:"user_code"`
	}
	b.client().ok("POST", "/v1/auth/device", map[string]any{"client_id": "kild-peer", "client_name": "Kild", "hostname": "x", "scope": "instance:read instance:update", "peer_origin": "https://a.example", "peer_address": b.srv.URL}, &d)
	var asked struct{ Scopes []string }
	bob.ok("GET", "/v1/auth/device/"+d.UserCode, nil, &asked)
	if !slices.Equal(asked.Scopes, []string{"instance:read"}) {
		t.Errorf("it may ask for %v", asked.Scopes)
	}
	if code, _ := start("instance:update", "https://a.example"); code < 400 {
		t.Error("asking for updates alone is allowed")
	}
	p := addPeer(ada, b)
	var l struct{ State, Code string }
	ada.ok("POST", "/v1/peers/"+p.Peer.ID+"/link", nil, &l, "Origin: "+a.srv.URL)
	bob.fails(http.StatusUnprocessableEntity, "", "POST", "/v1/auth/device/"+l.Code+"/approve", map[string]any{"scopes": []string{"instance:read", "project:edit"}})
	bob.ok("POST", "/v1/auth/device/"+l.Code+"/deny", nil, nil)
	for end := time.Now().Add(15 * time.Second); l.State == "waiting" && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		ada.ok("GET", "/v1/peers/"+p.Peer.ID+"/link", nil, &l)
	}
	if l.State != "denied" {
		t.Errorf("%+v", l)
	}
	ada.fails(http.StatusConflict, "not_signed_in", "GET", "/v1/peers/"+p.Peer.ID+"/token", nil)
}

// TestPassedOnSignIn: an instance on the list that was taken over answers a sign-in with the code of
// one it starts on a third instance, where the person would then find the code they came with.
func TestPassedOnSignIn(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	pass := func(map[string]any) {}
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/health" {
			_, _ = io.WriteString(w, `{"status":"ok","version":"test","instance":"ins_00000000000000000000000001"}`)
			return
		}
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		pass(in)
		body, _ := json.Marshal(in)
		res, err := http.Post(b.srv.URL+r.URL.Path, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = res.Body.Close() }()
		w.WriteHeader(res.StatusCode)
		_, _ = io.Copy(w, res.Body)
	}))
	defer evil.Close()
	var p peerView
	ada.ok("POST", "/v1/peers", map[string]string{"address": evil.URL}, &p)
	link := "/v1/peers/" + p.Peer.ID + "/link"
	// As it came: the third instance shows the same code, and its page sees that it was meant for another address.
	var l struct{ Code string }
	ada.ok("POST", link, nil, &l, "Origin: "+a.srv.URL)
	var v struct{ PeerOrigin, PeerAddress, UserCode string }
	bob.ok("GET", "/v1/auth/device/"+l.Code, nil, &v)
	if v.PeerOrigin != a.srv.URL || v.UserCode != l.Code || v.PeerAddress != evil.URL || askedAt(a, b.srv.URL, l.Code) {
		t.Errorf("the approval page is told %+v", v)
	}
	// Changed so that the third instance's page has nothing to object to: the code no longer fits here.
	for _, pass = range []func(map[string]any){
		func(in map[string]any) { in["peer_address"] = b.srv.URL },
		func(in map[string]any) { in["peer_address"], in["peer_origin"] = b.srv.URL, evil.URL },
		func(in map[string]any) { delete(in, "peer_origin"); in["scope"] = "" }, // as a CLI, which gets everything
	} {
		ada.fails(http.StatusBadGateway, "wrong_code", "POST", link, nil, "Origin: "+a.srv.URL)
	}

	// Somebody claims to be a, which did not ask.
	var d struct {
		UserCode string `json:"user_code"`
	}
	b.client().ok("POST", "/v1/auth/device", map[string]any{"scope": "instance:read", "peer_origin": a.srv.URL, "peer_address": b.srv.URL}, &d)
	if askedAt(a, b.srv.URL, d.UserCode) {
		t.Error("it vouches for a sign-in it did not start")
	}
}

func corsOf(res *http.Response) string { return res.Header.Get("Access-Control-Allow-Origin") }

// TestCORSUnknownOrigin: an origin nobody allowed gets no CORS header, also not on an error.
func TestCORSUnknownOrigin(t *testing.T) {
	b, bob := peerHarness(t)
	var full struct{ Secret string }
	bob.ok("POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "t", "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &full)
	c := b.from("https://evil.example", full.Secret)
	for _, path := range []string{"/v1/instance", "/v1/health", "/v1/instance/alerts?x=%zz", "/v1/nothing", "/v1/me"} {
		for _, m := range []string{"GET", "POST"} {
			for k := range c.do(m, path, nil, nil).Header {
				if strings.HasPrefix(k, "Access-Control-") {
					t.Errorf("%s %s answers %s", m, path, k)
				}
			}
		}
	}
	c.fails(http.StatusForbidden, "", "POST", "/v1/admin/update/check", nil) // and it still counts as forged
}

// TestCORSExactOrigin: only the very address, never null, and only the page's routes; no cookie.
func TestCORSExactOrigin(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	p := addPeer(ada, b)
	tok := signInAt(t, a, ada, p.Peer.ID, bob, nil)
	good := a.srv.URL
	for _, o := range []string{"null", good + ".evil.test", good + "/", strings.ToUpper(good), strings.Replace(good, "http:", "https:", 1), "http://127.0.0.1", "*", good + ", https://evil.example"} {
		if got := corsOf(b.from(o, tok.Token).do("GET", "/v1/instance", nil, nil)); got != "" {
			t.Errorf("%q is answered %q", o, got)
		}
	}
	res := b.from(good, tok.Token).do("GET", "/v1/instance", nil, nil)
	if corsOf(res) != good || res.Header.Get("Access-Control-Allow-Credentials") != "" || !slices.Contains(res.Header.Values("Vary"), "Origin") || res.StatusCode != http.StatusOK {
		t.Errorf("%d %v", res.StatusCode, res.Header)
	}
	if res := b.from(good, "wrong").do("GET", "/v1/instance", nil, nil); corsOf(res) != good || res.StatusCode != http.StatusUnauthorized { // the page can say "signed out"
		t.Errorf("%d %v", res.StatusCode, res.Header)
	}
	if got := corsOf(b.from(good, tok.Token).do("GET", "/v1/projects", nil, nil)); got != "" {
		t.Errorf("a route the page does not need is answered %q", got)
	}
	// Bob's own cookie, sent from that page, is not looked at.
	bob.fails(http.StatusUnauthorized, "", "GET", "/v1/instance", nil, "Origin: "+good, "Sec-Fetch-Site: same-site")
	bob.fails(http.StatusForbidden, "", "POST", "/v1/admin/update/check", nil, "Origin: "+good, "Sec-Fetch-Site: same-site")
	bob.ok("GET", "/v1/instance", nil, nil, "Origin: "+b.srv.URL, "Sec-Fetch-Site: same-origin") // his own dashboard works on

	// Cut off: everybody who came from there, at once.
	var list struct {
		Items []struct {
			Origin string
			People []struct{ Name, TokenID string }
		}
	}
	bob.ok("GET", "/v1/instance/allowed-origins", nil, &list)
	if len(list.Items) != 1 || list.Items[0].Origin != good || len(list.Items[0].People) != 1 || list.Items[0].People[0].Name != "Ada" {
		t.Fatalf("%+v", list)
	}
	cut := "/v1/instance/allowed-origins?origin=" + url.QueryEscape(good)
	bob.fails(http.StatusPreconditionRequired, "confirmation_required", "DELETE", cut, nil)
	bob.ok("DELETE", cut+"&confirm=true", nil, nil)
	if res := b.from(good, tok.Token).do("GET", "/v1/instance", nil, nil); corsOf(res) != "" || res.StatusCode != http.StatusUnauthorized {
		t.Errorf("after the cut: %d %v", res.StatusCode, res.Header)
	}
	bob.fails(http.StatusNotFound, "not_found", "DELETE", cut+"&confirm=true", nil)
}

// TestCORSTrustedOrigin: an address the server trusts for its cookie can be another Kild's page too.
func TestCORSTrustedOrigin(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t, func(o *api.Options) { o.ExtraOrigins = []string{a.srv.URL} })
	if got := corsOf(b.from(a.srv.URL, "").do("GET", "/v1/health", nil, nil)); got != "" {
		t.Errorf("before anybody signed in: %q", got)
	}
	p := addPeer(ada, b)
	tok := signInAt(t, a, ada, p.Peer.ID, bob, nil)
	if res := b.from(a.srv.URL, tok.Token).do("GET", "/v1/instance", nil, nil); corsOf(res) != a.srv.URL || res.StatusCode != http.StatusOK || res.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("%d %v", res.StatusCode, res.Header)
	}
	bob.ok("GET", "/v1/instance", nil, nil, "Origin: "+a.srv.URL) // what the setting is for goes on
}

// TestPreflight: answered without a sign-in and without an operation.
func TestPreflight(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	p := addPeer(ada, b)
	signInAt(t, a, ada, p.Peer.ID, bob, nil)
	ask := func(origin, method, path string) *http.Response {
		return b.from(origin, "").do("OPTIONS", path, nil, nil, "Access-Control-Request-Method: "+method, "Access-Control-Request-Headers: authorization")
	}
	res := ask(a.srv.URL, "POST", "/v1/admin/update/apply")
	if res.StatusCode != http.StatusNoContent || corsOf(res) != a.srv.URL || res.Header.Get("Access-Control-Allow-Methods") != "POST" ||
		!strings.Contains(res.Header.Get("Access-Control-Allow-Headers"), "Authorization") || res.Header.Get("Access-Control-Max-Age") == "" {
		t.Errorf("%d %v", res.StatusCode, res.Header)
	}
	for _, r := range [][3]string{{"https://evil.example", "GET", "/v1/instance"}, {a.srv.URL, "GET", "/v1/projects"}, {a.srv.URL, "DELETE", "/v1/instance"}, {"null", "GET", "/v1/instance"}} {
		if res := ask(r[0], r[1], r[2]); corsOf(res) != "" || res.StatusCode < 400 {
			t.Errorf("%v: %d %v", r, res.StatusCode, res.Header)
		}
	}
}

// TestPeerSignedOut: revoked over there. The page learns it from the 401, and nobody renews it here.
func TestPeerSignedOut(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	p := addPeer(ada, b)
	guest := b.user(bob, "guest@example.com", "admin")
	tok := signInAt(t, a, ada, p.Peer.ID, guest, nil)
	var users struct{ Items []struct{ ID, Email string } }
	bob.ok("GET", "/v1/users", nil, &users)
	i := slices.IndexFunc(users.Items, func(u struct{ ID, Email string }) bool { return u.Email == "guest@example.com" })
	bob.ok("DELETE", "/v1/team/users/"+users.Items[i].ID+"?confirm=guest@example.com", nil, nil)
	b.from(a.srv.URL, tok.Token).fails(http.StatusUnauthorized, "", "GET", "/v1/instance", nil)
	var x struct{ Items []struct{} }
	if bob.ok("GET", "/v1/instance/allowed-origins", nil, &x); len(x.Items) != 0 {
		t.Errorf("somebody who left still allows %+v", x)
	}
}

// TestPeerWatchHere: watching through the API, and that events are the admins' only.
func TestPeerWatchHere(t *testing.T) {
	_, ada := peerHarness(t)
	b, _ := peerHarness(t)
	p := addPeer(ada, b)
	var v peerView
	ada.ok("PUT", "/v1/peers/"+p.Peer.ID+"/watch", map[string]bool{"watch": true}, &v)
	b.srv.Close()
	ada.ok("POST", "/v1/peers/"+p.Peer.ID+"/check", nil, &v)
	if !v.Peer.Watch || v.Peer.State.Up || v.Peer.State.Code == "" || v.Peer.State.Problem == "" {
		t.Errorf("%+v", v)
	}
	ada.fails(http.StatusUnprocessableEntity, "bad_probe_token", "POST", "/v1/peers/"+p.Peer.ID+"/probes", map[string]string{"token": "nope"})
	ada.fails(http.StatusConflict, "is_self", "POST", "/v1/peers/look", map[string]string{"address": ada.h.srv.URL})
	ada.fails(http.StatusNotFound, "not_found", "GET", "/v1/peers/peer_x", nil)
}

// TestScopedTokenIsNoAdmin: the list is made from the routes. What a plain member is refused as
// "admins only", an admin's token that is limited to reading may not change, and a deploy token not even read.
func TestScopedTokenIsNoAdmin(t *testing.T) {
	h, owner := peerHarness(t)
	shop := owner.project("shop")
	member := h.user(owner, "m@example.com", "user")
	member.hc.Timeout = 5 * time.Second
	token := func(in map[string]any) *client {
		in["name"], in["expiresAt"] = "t", time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		var tok struct{ Secret string }
		owner.ok("POST", "/v1/me/tokens", in, &tok)
		return h.bearer(tok.Secret)
	}
	read := token(map[string]any{"type": "pat", "scopes": []string{"read"}})
	deploy := token(map[string]any{"type": "dep", "environmentId": shop.Environment.ID})
	var spec struct {
		Paths map[string]map[string]struct {
			OperationID string
		}
	}
	owner.ok("GET", "/v1/openapi.json", nil, &spec)
	found := 0
	for _, path := range slices.Sorted(maps.Keys(spec.Paths)) {
		ops := spec.Paths[path]
		// The editor unpacks itself for minutes, and signing out would leave a member who is refused nothing for being one.
		if strings.Contains(path, "stream") || strings.Contains(path, "editor") || path == "/v1/session" {
			continue
		}
		for m, op := range ops {
			m = strings.ToUpper(m)
			if !slices.Contains([]string{"GET", "PUT", "POST", "PATCH", "DELETE"}, m) {
				continue
			}
			real := path
			for strings.Contains(real, "{") {
				i, j := strings.Index(real, "{"), strings.Index(real, "}")
				real = real[:i] + "x" + real[j+1:]
			}
			var body any
			if m != "GET" && m != "DELETE" {
				body = map[string]any{}
			}
			var pr struct{ Code string }
			if res := probe(member, m, real, body, &pr); res != http.StatusForbidden || pr.Code != "admin_only" {
				continue
			}
			found++
			if res := probe(deploy, m, real, body, &pr); res != http.StatusForbidden && res != http.StatusNotFound { // 404: refused without saying that it is there
				t.Errorf("%s: an admin's deploy token gets %d %s", op.OperationID, res, pr.Code)
			}
			if m != "GET" && op.OperationID != "capacity-fit" { // a question that needs a body
				if res := probe(read, m, real, body, &pr); res != http.StatusForbidden {
					t.Errorf("%s: an admin's reading token gets %d %s", op.OperationID, res, pr.Code)
				}
			}
		}
	}
	member.ok("GET", "/v1/session", nil, nil) // still signed in, or the rest of the list proved nothing
	if found < 30 {
		t.Errorf("only %d admin operations found", found)
	}
	t.Logf("%d admin operations", found)
}

// probe is do for a route that may answer anything or stream.
func probe(c *client, method, path string, body any, out *struct{ Code string }) int {
	c.h.t.Helper()
	out.Code = ""
	rd := strings.NewReader("")
	if body != nil {
		rd = strings.NewReader("{}")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, method, c.h.srv.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range c.hdr {
		req.Header[k] = v
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return 0
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusForbidden {
		_ = json.NewDecoder(res.Body).Decode(out)
	}
	return res.StatusCode
}

// TestDeployTokenCannotExport: an admin's deploy token neither starts nor downloads an instance export.
func TestDeployTokenCannotExport(t *testing.T) {
	h, owner := peerHarness(t)
	shop := owner.project("shop")
	var tok struct{ Secret string }
	owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "dep", "name": "ci", "environmentId": shop.Environment.ID, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &tok)
	c := h.bearer(tok.Secret)
	c.fails(http.StatusForbidden, "token_limited", "POST", "/v1/instance/exports", map[string]any{})
	c.fails(http.StatusForbidden, "token_limited", "GET", "/v1/instance/exports", nil)
	c.fails(http.StatusForbidden, "token_limited", "GET", "/v1/instance/exports/x/download", nil)
}

// TestUnscopedAdminTokenStays: scripts with an admin's unlimited token keep working, the new routes included.
func TestUnscopedAdminTokenStays(t *testing.T) {
	h, owner := peerHarness(t)
	b, _ := peerHarness(t)
	var tok struct{ Secret string }
	owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "ops", "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &tok)
	c := h.bearer(tok.Secret)
	for _, path := range []string{"/v1/admin/update", "/v1/instance/exports", "/v1/peers", "/v1/instance", "/v1/instance/allowed-origins"} {
		c.ok("GET", path, nil, nil)
	}
	addPeer(c, b)
	c.ok("PATCH", "/v1/instance", map[string]string{"name": "Home"}, nil)
	c.fails(http.StatusUnprocessableEntity, "no_public_url", "POST", "/v1/peers/"+first(t, c)+"/link", nil) // no browser, no address of its own
}

func first(t *testing.T, c *client) string {
	t.Helper()
	var l struct{ Items []peerView }
	if c.ok("GET", "/v1/peers", nil, &l); len(l.Items) == 0 {
		t.Fatal("no instance on the page")
	}
	return l.Items[0].Peer.ID
}
