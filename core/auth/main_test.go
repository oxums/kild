package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
)

// TestMainMay: what a session through the main instance is worth, by role, setting and when this browser
// last proved who it is.
func TestMainMay(t *testing.T) {
	s, _, cfg := newService(t)
	now := time.Now()
	s.now = func() time.Time { return now }
	never, just, old, ahead := time.Time{}, now, now.Add(-7*24*time.Hour), now.Add(time.Hour)
	for _, x := range []struct {
		setting string
		role    domain.InstanceRole
		at      time.Time
		want    error
	}{
		{"confirm", domain.InstanceUser, never, nil},
		{"never", domain.InstanceUser, never, nil},
		{"confirm", domain.InstanceOwner, just, nil},
		{"confirm", domain.InstanceOwner, never, ErrConfirm},
		{"confirm", domain.InstanceAdmin, old, ErrConfirm},
		{"confirm", domain.InstanceAdmin, ahead, ErrConfirm}, // a clock that was set back
		{"allow", domain.InstanceAdmin, never, nil},
		{"never", domain.InstanceAdmin, just, ErrMainAdmins},
	} {
		if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "peers.signin.admins", x.setting, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.MainMay(&domain.User{Role: x.role}, x.at); !errors.Is(err, x.want) {
			t.Errorf("%s, %s, %s: %v", x.setting, x.role, x.at, err)
		}
	}
	through := &domain.Session{Provider: domain.SSOMain}
	for name, x := range map[string]struct {
		p    Principal
		want error
	}{
		"through it":            {Principal{Session: through}, ErrConfirm},
		"through it, confirmed": {Principal{Session: through, ConfirmedAt: just}, nil},
		"with the password":     {Principal{Session: &domain.Session{}}, nil},
		"another provider":      {Principal{Session: &domain.Session{Provider: "sso_x"}}, nil},
		"a token made in one":   {Principal{Token: &domain.Token{Device: &domain.TokenDevice{Via: domain.SSOMain}}}, nil},
	} {
		if err := s.Lasting(&x.p); !errors.Is(err, x.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestMainSessionEnds: it lives for peers.signin.session.max, however much it is used, and a shorter
// setting counts at once. An ordinary session goes on.
func TestMainSessionEnds(t *testing.T) {
	s, _, cfg := newService(t)
	ctx := context.Background()
	owner, own := setupOwner(t, s)
	now := time.Now()
	s.now = func() time.Time { return now }
	set := func(key string, v any) {
		t.Helper()
		if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""); err != nil {
			t.Fatal(err)
		}
	}
	set("peers.signin.admins", "allow")
	set("peers.signin.session.max", int64(3*time.Hour/time.Millisecond))
	_, secret, err := s.OpenMainSession(ctx, s.st, owner.User, time.Time{}, Meta{})
	if err != nil {
		t.Fatal(err)
	}
	in := func(secret string) error { _, err := s.AuthenticateSecret(ctx, secret, ""); return err }
	for range 5 {
		if err := in(secret); err != nil {
			t.Fatalf("after %s: %v", now, err)
		}
		now = now.Add(30 * time.Minute)
	}
	set("peers.signin.session.max", int64(time.Hour/time.Millisecond))
	if err := in(secret); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("the shorter setting: %v", err)
	}
	set("peers.signin.session.max", int64(3*time.Hour/time.Millisecond))
	now = now.Add(31 * time.Minute)
	if err := in(secret); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("used all the time: %v", err)
	}
	if err := in(own); err != nil {
		t.Errorf("a session with the password: %v", err)
	}
	if _, _, err := s.OpenMainSession(ctx, s.st, &domain.User{ID: owner.User.ID, DisabledAt: &now}, now, Meta{}); !errors.Is(err, ErrDisabled) {
		t.Errorf("disabled: %v", err)
	}
}

// TestConfirmLock: whoever sits in a session of the main instance and guesses is locked out of confirming, and
// the person is not locked out of what they do in their own session.
func TestConfirmLock(t *testing.T) {
	s, _, _ := newService(t)
	ctx := context.Background()
	owner, _ := setupOwner(t, s)
	var locked *RateLimitError
	for range 50 {
		if err := s.Confirm(ctx, owner.User, "a guess"); errors.As(err, &locked) {
			break
		}
	}
	if locked == nil {
		t.Fatal("fifty guesses and no pause")
	}
	if err := s.Confirm(ctx, owner.User, "correct horse battery"); !errors.As(err, &locked) {
		t.Errorf("the right one during the pause: %v", err)
	}
	if err := s.Reauthenticate(ctx, owner.User, "correct horse battery"); err != nil {
		t.Errorf("the person themselves: %v", err)
	}
}

// TestConfirmCookie: it counts for the person who entered the password, until that password changes.
func TestConfirmCookie(t *testing.T) {
	s, st, _ := newService(t)
	ctx := context.Background()
	owner, _ := setupOwner(t, s)
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	c, at, err := s.ConfirmCookie(r, owner.User)
	if err != nil || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Name != confirmCookie {
		t.Fatalf("%+v %v", c, err)
	}
	reads := func(value string, u *domain.User) time.Time {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: c.Name, Value: value})
		return s.ConfirmedAt(r, u)
	}
	if got := reads(c.Value, owner.User); !got.Equal(at) {
		t.Errorf("%s, want %s", got, at)
	}
	other := *owner.User
	other.ID = "usr_somebody_else"
	hash, err := s.HashPassword("another long password")
	if err != nil {
		t.Fatal(err)
	}
	changed := *owner.User
	changed.PasswordHash = hash
	elsewhere, err := st.Sealer().Seal(ctx, st, secrets.Instance, "sso/client-secret", []byte(owner.User.ID+"|1|x"))
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]time.Time{"somebody else": reads(c.Value, &other), "a new password": reads(c.Value, &changed), "made up": reads("x", owner.User), "sealed for something else": reads(elsewhere, owner.User)} {
		if !got.IsZero() {
			t.Errorf("%s: %s", name, got)
		}
	}
	// It opens nothing by itself.
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: CookieName, Value: c.Value})
	if _, err := s.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("as a session: %v", err)
	}
	// On https it has a name that no other site under the same domain can plant.
	r.Header.Set("X-Forwarded-Proto", "https")
	if c, _, err = s.ConfirmCookie(r, owner.User); err != nil || c.Name != confirmCookieSecure || !c.Secure || c.Path != "/" || c.Domain != "" {
		t.Errorf("%+v %v", c, err)
	}
}
