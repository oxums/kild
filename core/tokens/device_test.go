package tokens_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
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
	if tokens.NormalizeCode(" wdjb-mjht ") != "WDJBMJHT" || tokens.DisplayCode("WDJBMJHT") != "WDJB-MJHT" || tokens.DisplayCode("BCDFGHJ") != "BCDF-GHJ" {
		t.Fatal("code formatting")
	}
}
