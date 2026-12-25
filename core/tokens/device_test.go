package tokens_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tokens"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func deviceFixture(t *testing.T) (*fixture, *tokens.Service, *clock) {
	f := newFixture(t)
	c := &clock{t: time.Now()}
	svc := tokens.New(tokens.Options{Store: f.st, Config: f.cfg, Auth: f.auth, Authz: f.az, Notify: f.sent, Now: c.now})
	return f, svc, c
}

func session(p *auth.Principal) *auth.Principal {
	return &auth.Principal{User: p.User, Session: &domain.Session{ID: "ses_test", UserID: p.User.ID}}
}

func xcode(t *testing.T, err error) string {
	t.Helper()
	var xe *tokens.ExchangeError
	if !errors.As(err, &xe) {
		t.Fatalf("want an ExchangeError, got %v", err)
	}
	return xe.Code
}

func poll(f *fixture, svc *tokens.Service, code string) (*tokens.ExchangeResult, error) {
	return svc.Exchange(f.ctx, tokens.ExchangeRequest{GrantType: tokens.GrantDeviceCode, DeviceCode: code, IP: "203.0.113.7"})
}

func start(t *testing.T, f *fixture, svc *tokens.Service, ip string) *tokens.DeviceGrant {
	t.Helper()
	g, err := svc.StartDevice(f.ctx, tokens.DeviceStart{ClientName: "kild CLI", Hostname: "LAPTOP-7", OS: "windows", Arch: "amd64", Version: "0.4.2", IP: ip})
	must(t, err)
	return g
}

func TestDeviceFlowApproveAndCollect(t *testing.T) {
	f, svc, c := deviceFixture(t)
	g := start(t, f, svc, "203.0.113.7")
	if len(g.UserCode) != 9 || g.UserCode[4] != '-' || strings.ContainsAny(g.UserCode, "AEIOUY") || g.Interval != 5 || g.ExpiresIn != 600 {
		t.Fatalf("grant %+v", g)
	}
	if _, err := poll(f, svc, g.DeviceCode); xcode(t, err) != "authorization_pending" {
		t.Fatalf("first poll: %v", err)
	}
	c.add(time.Second)
	if _, err := poll(f, svc, g.DeviceCode); xcode(t, err) != "slow_down" {
		t.Fatalf("early poll: %v", err)
	}
	if _, err := poll(f, svc, g.DeviceCode+"x"); xcode(t, err) != "invalid_grant" {
		t.Fatalf("wrong device code: %v", err)
	}

	// An API token may not approve; the session may, with typed-in casing.
	tok, secret, err := f.auth.CreateToken(f.ctx, f.ada.User.ID, auth.TokenInput{Type: domain.TokenPersonal, Name: "t", ExpiresAt: time.Now().Add(time.Hour)})
	must(t, err)
	_ = tok
	if _, err := svc.GetDevice(f.ctx, f.as(secret), g.UserCode, "203.0.113.9"); err == nil {
		t.Fatal("a token looked up a device request")
	}
	v, err := svc.GetDevice(f.ctx, session(f.ada), strings.ToLower(strings.ReplaceAll(g.UserCode, "-", " ")), "203.0.113.9")
	must(t, err)
	if v.State != tokens.DevicePending || v.Network != "same_network" || v.TokenName != "kild CLI on LAPTOP-7" || v.LifetimeSeconds != int64(90*24*3600) {
		t.Fatalf("view %+v", v)
	}
	v, err = svc.ApproveDevice(f.ctx, session(f.ada), g.UserCode, "198.51.100.1", tokens.ApproveInput{Scopes: []string{"read"}, LifetimeSeconds: 3600})
	must(t, err)
	if v.State != tokens.DeviceApproved || v.Network != "different_network" {
		t.Fatalf("approved view %+v", v)
	}
	if _, err := svc.DenyDevice(f.ctx, session(f.ada), g.UserCode, ""); err == nil {
		t.Fatal("denied an approved request")
	}

	c.add(20 * time.Second)
	res, err := poll(f, svc, g.DeviceCode)
	must(t, err)
	if res.User.ID != f.ada.User.ID || res.Token.Source != tokens.SourceCLI || res.Token.Device == nil || res.Token.Device.Hostname != "LAPTOP-7" ||
		res.Token.Device.IP != "203.0.113.7" || strings.Join(res.Token.Scopes, ",") != "read" || res.Token.ExpiresAt.Sub(c.now()) > time.Hour+time.Minute {
		t.Fatalf("result %+v %+v", res.Token, res.Token.Device)
	}
	p := f.as(res.Secret)
	if p.User.ID != f.ada.User.ID {
		t.Fatal("token acts as someone else")
	}
	list, err := f.st.ListTokens(f.ctx, f.ada.User.ID)
	must(t, err)
	var stored *domain.Token
	for _, x := range list {
		if x.ID == res.Token.ID {
			stored = x
		}
	}
	if stored == nil || stored.Source != "cli" || stored.Device == nil || stored.Device.OS != "windows" {
		t.Fatalf("stored %+v", stored)
	}
	if len(f.sent.sent) != 1 || f.sent.sent[0].Event != "token.cli_linked" || !strings.Contains(f.sent.sent[0].Title, "203.0.113.7") {
		t.Fatalf("notifications %+v", f.sent.sent)
	}

	c.add(20 * time.Second)
	if _, err := poll(f, svc, g.DeviceCode); xcode(t, err) != "invalid_grant" {
		t.Fatalf("second collect: %v", err)
	}
	v, err = svc.GetDevice(f.ctx, session(f.ada), g.UserCode, "")
	must(t, err)
	if v.State != tokens.DeviceLinked || v.TokenID != res.Token.ID {
		t.Fatalf("linked view %+v", v)
	}

	// Rotation keeps the CLI mark; rename changes the name.
	rot, err := svc.Rotate(f.ctx, p, res.Token.ID, nil)
	must(t, err)
	if rot.Token.Source != "cli" || rot.Token.Device == nil {
		t.Fatalf("rotated %+v", rot.Token)
	}
	r, err := svc.Rename(f.ctx, session(f.ada), rot.Token.ID, "  work laptop ")
	must(t, err)
	if r.Name != "work laptop" {
		t.Fatalf("renamed %q", r.Name)
	}
	if _, err := svc.Rename(f.ctx, f.as(rot.Secret), res.Token.ID, "x"); err == nil {
		t.Fatal("a read-only token renamed another token")
	}
}

func TestDeviceFlowDenyExpireAndLimits(t *testing.T) {
	f, svc, c := deviceFixture(t)
	g := start(t, f, svc, "203.0.113.8")
	_, err := svc.DenyDevice(f.ctx, session(f.eve), g.UserCode, "")
	must(t, err)
	if _, err := poll(f, svc, g.DeviceCode); xcode(t, err) != "access_denied" {
		t.Fatalf("denied: %v", err)
	}

	g2 := start(t, f, svc, "203.0.113.8")
	c.add(11 * time.Minute)
	if _, err := poll(f, svc, g2.DeviceCode); xcode(t, err) != "expired_token" {
		t.Fatalf("expired: %v", err)
	}
	if _, err := svc.ApproveDevice(f.ctx, session(f.ada), g2.UserCode, "", tokens.ApproveInput{}); err == nil {
		t.Fatal("approved an expired code")
	}

	must(t, f.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.cli.max_pending_per_address", 2, ""))
	start(t, f, svc, "203.0.113.10")
	start(t, f, svc, "203.0.113.10")
	if _, err := svc.StartDevice(f.ctx, tokens.DeviceStart{IP: "203.0.113.10"}); xcode(t, err) != "slow_down" {
		t.Fatalf("pending limit: %v", err)
	}
	start(t, f, svc, "203.0.113.11") // other addresses are not affected
	start(t, f, svc, "2001:db8:1:2::1")
	start(t, f, svc, "2001:db8:1:2::2")
	if _, err := svc.StartDevice(f.ctx, tokens.DeviceStart{IP: "2001:db8:1:2:3::9"}); xcode(t, err) != "slow_down" { // one machine has all of them
		t.Fatalf("pending limit of a /64: %v", err)
	}
	start(t, f, svc, "2001:db8:1:3::1")

	must(t, f.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.cli.code_attempts", 3, ""))
	for range 3 {
		if _, err := svc.GetDevice(f.ctx, session(f.eve), "BCDF-GHJK", ""); err == nil {
			t.Fatal("found a code that was never issued")
		}
	}
	_, err = svc.GetDevice(f.ctx, session(f.eve), g.UserCode, "")
	var de *tokens.DeviceError
	if !errors.As(err, &de) || de.Status != 429 {
		t.Fatalf("guess limit: %v", err)
	}

	must(t, f.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.cli.enabled", false, ""))
	if _, err := svc.StartDevice(f.ctx, tokens.DeviceStart{IP: "203.0.113.12"}); xcode(t, err) != "unauthorized_client" {
		t.Fatalf("disabled: %v", err)
	}
}

func TestDeviceHelpers(t *testing.T) {
	for _, c := range []struct{ a, b, want string }{
		{"203.0.113.7", "203.0.113.7", "same_address"},
		{"127.0.0.1", "::1", "same_address"},
		{"203.0.113.7", "203.0.113.200", "same_network"},
		{"203.0.113.7", "198.51.100.7", "different_network"},
		{"2001:db8::1", "2001:db8::2", "same_network"},
		{"2001:db8::1", "2001:db9::1", "different_network"},
		{"", "203.0.113.7", "different_network"},
	} {
		if got := tokens.Network(c.a, c.b); got != c.want {
			t.Errorf("Network(%q, %q) = %s, want %s", c.a, c.b, got, c.want)
		}
	}
	if tokens.NormalizeCode(" wdjb-mjht ") != "WDJBMJHT" || tokens.DisplayCode("WDJBMJHT") != "WDJB-MJHT" || tokens.DisplayCode("BCDFGHJ") != "BCDF-GHJ" ||
		tokens.NormalizeCode("482915 073642") != "482915073642" || tokens.DisplayCode("482915073642") != "482915-073642" {
		t.Fatal("code formatting")
	}
	for raw, want := range map[string]string{"https://Kild.example.com:443/": "https://kild.example.com", "http://10.0.0.5:8080": "http://10.0.0.5:8080", "https://[2001:DB8:0:0::1]:8443": "https://[2001:db8::1]:8443", "https://[fe80::1%25eth0]": "", "https://my_kild.example": "https://my_kild.example",
		"https://münchen.example:8443": "https://xn--mnchen-3ya.example:8443", "https://kild.еxample.com": "https://kild.xn--xample-2of.com", // that e is Cyrillic
		"https://kild.example.com\u202e.evil.example": "", "https://a b": "", "https://a.example/x": "", "https://a.example?x": "", "https://u@a.example": "", "ftp://a.example": "", "null": "", "": ""} {
		if got := tokens.PeerOrigin(raw); got != want {
			t.Errorf("PeerOrigin(%q) = %q, want %q", raw, got, want)
		}
	}
}

// TestPeerCodeIsNoCLICode: another Kild's code has a form of its own, and who asks cannot write over
// the approval page with what it calls itself.
func TestPeerCodeIsNoCLICode(t *testing.T) {
	f, svc, _ := deviceFixture(t)
	g, err := svc.StartDevice(f.ctx, tokens.DeviceStart{ClientName: "Ki\x1b[2Jld", Hostname: "\u202eemoh\n\t of  Ada\u200b", Scope: "instance:read", PeerOrigin: "https://home.example", PeerAddress: "https://Here.example/", IP: "203.0.113.7"})
	must(t, err)
	if !tokens.IsPeerCode(g.UserCode, "https://home.example", "https://here.example") || tokens.IsPeerCode(g.UserCode, "https://home.example", "https://there.example") || tokens.IsPeerCode(g.UserCode, "https://there.example", "https://here.example") {
		t.Errorf("code %q", g.UserCode)
	}
	v, err := svc.GetDevice(f.ctx, session(f.ada), strings.Replace(g.UserCode, "-", " ", 1), "")
	must(t, err)
	if v.UserCode != g.UserCode || v.ClientName != "Ki [2Jld" || v.Hostname != "emoh of Ada" || v.PeerAddress != "https://here.example" {
		t.Errorf("%+v", v)
	}
	if c := start(t, f, svc, "203.0.113.8").UserCode; strings.ContainsAny(c, "0123456789") {
		t.Errorf("the CLI got %q", c)
	}
}

// peerAccess signs in from the Instances page at origin and returns the access.
func peerAccess(t *testing.T, f *fixture, svc *tokens.Service, who *auth.Principal, origin string) *tokens.ExchangeResult {
	t.Helper()
	g := approvedPeer(t, f, svc, who, origin)
	res, err := poll(f, svc, g.DeviceCode)
	must(t, err)
	return res
}

func approvedPeer(t *testing.T, f *fixture, svc *tokens.Service, who *auth.Principal, origin string) *tokens.DeviceGrant {
	t.Helper()
	g, err := svc.StartDevice(f.ctx, tokens.DeviceStart{ClientName: "Kild", Hostname: "x", Scope: "instance:read", PeerOrigin: origin, PeerAddress: "https://here.example", IP: "203.0.113.7"})
	must(t, err)
	_, err = svc.ApproveDevice(f.ctx, session(who), g.UserCode, "", tokens.ApproveInput{})
	must(t, err)
	return g
}

func worksFor(t *testing.T, f *fixture, now time.Time, who *auth.Principal, origin string) (n int) {
	t.Helper()
	list, err := f.st.ListTokens(f.ctx, who.User.ID)
	must(t, err)
	for _, x := range list {
		if x.Device != nil && x.Device.Origin == origin && tokens.Active(x, now) {
			n++
		}
	}
	return n
}

// TestCutOffCannotBeOutrun: a thief who renews without a pause, a code that was approved before, and
// somebody who is disabled for now: after the cut-off nothing of that address works, and no other is touched.
func TestCutOffCannotBeOutrun(t *testing.T) {
	const bad, good = "https://bad.example", "https://good.example"
	f, svc, c := deviceFixture(t)
	must(t, f.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.cli.max_pending_per_address", 100, ""))
	stolen, kept := peerAccess(t, f, svc, f.ada, bad), peerAccess(t, f, svc, f.ada, good)
	peerAccess(t, f, svc, f.eve, bad)
	at := c.now()
	eve, err := f.st.GetUser(f.ctx, f.eve.User.ID)
	must(t, err)
	eve.DisabledAt = &at
	must(t, f.st.UpdateUser(f.ctx, eve))
	waiting := approvedPeer(t, f, svc, f.ada, bad)

	flooding, flood := context.WithCancel(f.ctx)
	flooded := make(chan struct{})
	go func() { // anybody may ask for codes in its name, and that must not keep the admin waiting
		defer close(flooded)
		for i := 0; flooding.Err() == nil; i++ {
			_, _ = svc.StartDevice(f.ctx, tokens.DeviceStart{Scope: "instance:read", PeerOrigin: bad, PeerAddress: "https://here.example", IP: fmt.Sprintf("198.51.%d.%d", i/250%250, i%250)})
		}
	}()
	defer func() { flood(); <-flooded }()
	renewed, ended := make(chan struct{}), make(chan struct{})
	go func() { // it holds the newest it got, and stops when it is refused
		defer close(ended)
		cur, first := stolen, true
		for {
			r, err := svc.Rotate(f.ctx, &auth.Principal{User: f.ada.User, Token: cur.Token}, cur.Token.ID, nil)
			if first {
				close(renewed)
				first = false
			}
			if err != nil {
				return
			}
			cur = &tokens.ExchangeResult{Token: r.Token, Secret: r.Secret}
		}
	}()
	<-renewed
	n, err := svc.CutOff(f.ctx, bad)
	must(t, err)
	<-ended
	if n < 3 || worksFor(t, f, c.now(), f.ada, bad) != 0 || worksFor(t, f, c.now(), f.eve, bad) != 0 {
		t.Errorf("%d ended, %d and %d still work", n, worksFor(t, f, c.now(), f.ada, bad), worksFor(t, f, c.now(), f.eve, bad))
	}
	if _, err := poll(f, svc, waiting.DeviceCode); err == nil {
		t.Error("the code that was approved before still gives an access")
	}
	if worksFor(t, f, c.now(), f.ada, good) != 1 {
		t.Error("the other page lost its access")
	}
	if _, err := svc.Rotate(f.ctx, &auth.Principal{User: f.ada.User, Token: kept.Token}, kept.Token.ID, nil); err != nil {
		t.Error(err)
	}
}

// TestRevokeEndsTheSignIn: the message about a new access names its first id. A thief renews at once,
// so revoking that id ends the renewals too, and nothing else.
func TestRevokeEndsTheSignIn(t *testing.T) {
	const page = "https://home.example"
	f, svc, c := deviceFixture(t)
	first := peerAccess(t, f, svc, f.ada, page)
	c.add(time.Minute)
	other := peerAccess(t, f, svc, f.ada, page)
	id, now := first.Token.ID, time.Duration(0)
	for range 2 {
		r, err := svc.Rotate(f.ctx, &auth.Principal{User: f.ada.User, Token: first.Token}, first.Token.ID, &now)
		must(t, err)
		first = &tokens.ExchangeResult{Token: r.Token, Secret: r.Secret}
	}
	if err := svc.Revoke(f.ctx, f.eve.User.ID, id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("somebody else's: %v", err)
	}
	must(t, svc.Revoke(f.ctx, f.ada.User.ID, id))
	if n := worksFor(t, f, c.now(), f.ada, page); n != 1 || f.as(other.Secret).User.ID != f.ada.User.ID {
		t.Errorf("%d work after revoking the first", n)
	}
	if err := svc.Revoke(f.ctx, f.ada.User.ID, id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a second time: %v", err)
	}
	// A token of one's own is replaced to throw the old one away: the new one stays.
	pat, _, err := f.auth.CreateToken(f.ctx, f.ada.User.ID, auth.TokenInput{Type: domain.TokenPersonal, Name: "ops", ExpiresAt: c.now().Add(time.Hour)})
	must(t, err)
	r, err := svc.Rotate(f.ctx, session(f.ada), pat.ID, nil)
	must(t, err)
	must(t, svc.Revoke(f.ctx, f.ada.User.ID, pat.ID))
	if f.as(r.Secret).User.ID != f.ada.User.ID {
		t.Error("the new token was revoked with the old one")
	}
}

// TestRenewalDoesNotMultiply: the one before works a while longer, and renewing it again and again
// does not give many: at most it and the newest work, and a second sign-in is its own.
func TestRenewalDoesNotMultiply(t *testing.T) {
	const page = "https://home.example"
	f, svc, c := deviceFixture(t)
	first := peerAccess(t, f, svc, f.ada, page)
	self := &auth.Principal{User: f.ada.User, Token: first.Token}
	var last *tokens.Rotated
	for range 4 {
		r, err := svc.Rotate(f.ctx, self, first.Token.ID, nil)
		must(t, err)
		last = r
	}
	if n := worksFor(t, f, c.now(), f.ada, page); n != 2 {
		t.Errorf("%d work", n)
	}
	if f.as(last.Secret).User.ID != f.ada.User.ID {
		t.Error("the newest does not work")
	}
	c.add(time.Minute)
	peerAccess(t, f, svc, f.ada, page)
	if n := worksFor(t, f, c.now(), f.ada, page); n != 3 {
		t.Errorf("a second sign-in ended the first: %d work", n)
	}
}

// TestRevokeEndsTheCLISignIn: the message about a new CLI names its first token too. Two commands that
// renew at the same moment both go on, and one kild link does not end another.
func TestRevokeEndsTheCLISignIn(t *testing.T) {
	f, svc, c := deviceFixture(t)
	link := func() *domain.Token {
		t.Helper()
		g := start(t, f, svc, "203.0.113.7")
		_, err := svc.ApproveDevice(f.ctx, session(f.ada), g.UserCode, "", tokens.ApproveInput{})
		must(t, err)
		r, err := poll(f, svc, g.DeviceCode)
		must(t, err)
		return r.Token
	}
	renew := func(old *domain.Token) *domain.Token {
		t.Helper()
		r, err := svc.Rotate(f.ctx, &auth.Principal{User: f.ada.User, Token: old}, old.ID, nil)
		must(t, err)
		return r.Token
	}
	works := func(want ...*domain.Token) {
		t.Helper()
		list, err := f.st.ListTokens(f.ctx, f.ada.User.ID)
		must(t, err)
		got := map[string]bool{}
		for _, x := range list {
			if tokens.Active(x, c.now()) {
				got[x.ID] = true
			}
		}
		for _, x := range want {
			if !got[x.ID] {
				t.Errorf("%s does not work", x.ID)
			}
		}
		if len(got) != len(want) {
			t.Errorf("%d work, not %d", len(got), len(want))
		}
	}
	first := link()
	c.add(time.Minute)
	other := link()
	a, b := renew(first), renew(first)
	works(first, a, b, other)
	last := renew(a)
	must(t, svc.Revoke(f.ctx, f.ada.User.ID, first.ID))
	works(other)
	_ = last

	// Linked before Kild noted when: its renewals are found all the same.
	was := *other.Device
	was.Since = time.Time{}
	old, _, err := f.auth.CreateToken(f.ctx, f.ada.User.ID, auth.TokenInput{Type: domain.TokenPersonal, Name: "old", ExpiresAt: c.now().Add(24 * time.Hour), Source: tokens.SourceCLI, Device: &was})
	must(t, err)
	x := renew(old)
	works(other, old, x, renew(x), renew(old))
	must(t, svc.Revoke(f.ctx, f.ada.User.ID, old.ID))
	works(other)
}
