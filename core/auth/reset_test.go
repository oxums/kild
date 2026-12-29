package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

const adasPassword = "correct horse battery" // what setupOwner gives her

// person adds an account to s. pw "" makes one that comes in with another provider.
func person(t *testing.T, s *Service, email, pw string) *domain.User {
	t.Helper()
	u := &domain.User{ID: domain.NewID(domain.PrefixUser), Email: email, Name: "Bo", Role: domain.InstanceUser}
	if pw != "" {
		var err error
		if u.PasswordHash, err = s.HashPassword(pw); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.st.CreateUser(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	return u
}

func link(t *testing.T, s *Service, u, by *domain.User) string {
	t.Helper()
	var secret string
	if err := s.st.Tx(context.Background(), func(tx store.Tx) (err error) {
		secret, _, err = s.NewPasswordLink(context.Background(), tx, u, by)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return secret
}

// signIn is a browser of u, and what its cookie holds. provider is "" for a password.
func signIn(t *testing.T, s *Service, u *domain.User, provider string) (*Principal, string) {
	t.Helper()
	sess, secret, err := s.newSession(context.Background(), s.st, u.ID, provider, Meta{})
	if err != nil {
		t.Fatal(err)
	}
	return &Principal{User: u, Session: sess}, secret
}

func (s *Service) opens(secret string) bool {
	_, err := s.AuthenticateSecret(context.Background(), secret, "")
	return err == nil
}

func TestCommonPasswords(t *testing.T) {
	s, _, cfg := newService(t)
	if n := len(common()); n != 10_000 {
		t.Fatalf("the list has %d", n)
	}
	about := []string{"Ann", "AnnSmith.Lee@example.com"}
	for _, pw := range []string{"password1", "PassWord1", "qwertyuiop", "11111111", "kildkild", "Kild-2026!", "ann-1987", "annsmith1", "lee.ann.smith", "annsmith.lee@example.com"} {
		err := s.CheckPassword(pw, about...)
		if !errors.Is(err, ErrWeakPassword) {
			t.Errorf("%s: %v", pw, err)
		} else if !strings.Contains(err.Error(), "those are tried first") || !strings.Contains(err.Error(), "Take a few words") {
			t.Errorf("%s: no reason and no way out: %v", pw, err)
		}
	}
	for _, pw := range []string{"correct horse battery", "ann likes horses", "xk29dkw0ql", "ann 48151623420815", "пароль для кошки"} {
		if err := s.CheckPassword(pw, about...); err != nil {
			t.Errorf("%s: %v", pw, err)
		}
	}
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.password.refuse_common", false, "")
	if err := s.CheckPassword("password1", about...); err != nil {
		t.Errorf("switched off: %v", err)
	}
}

// TestPasswordLinkOnce: a link sets one password and is gone, also when two use it at the same moment. Every
// session ends and nobody is signed in by it.
func TestPasswordLinkOnce(t *testing.T) {
	s, st, _ := newService(t)
	ctx := context.Background()
	ada, own := setupOwner(t, s)
	bo := person(t, s, "bo@example.com", "an old password")
	_, one := signIn(t, s, bo, "")
	_, two := signIn(t, s, bo, "sso_x")
	secret := link(t, s, bo, ada.User)
	l, err := s.OpenPasswordLink(ctx, " "+secret+"\n", "1.1.1.1")
	if err != nil || l.User.ID != bo.ID || l.By != ada.User.ID || l.ByName != "Ada" {
		t.Fatalf("%+v %v", l, err)
	}
	if recs, err := st.ListRecords(ctx, store.RecordFilter{Kind: KindPasswordLink}, store.Page{Limit: 10}); err != nil || len(recs.Items) != 1 || strings.Contains(string(recs.Items[0].Data)+recs.Items[0].ID, secret) {
		t.Errorf("the secret is in the database: %+v %v", recs, err)
	}
	if _, _, err := s.UsePasswordLink(ctx, secret, "password1", "1.1.1.1"); !errors.Is(err, ErrWeakPassword) {
		t.Errorf("a weak one: %v", err)
	}
	if !s.opens(one) {
		t.Error("a refused password ended a session")
	}
	var wg sync.WaitGroup
	got := make([]error, 6)
	ended := make([]int, len(got))
	for i := range got {
		wg.Go(func() {
			_, ended[i], got[i] = s.UsePasswordLink(ctx, secret, "a new password "+string(rune('a'+i)), "1.1.1.1")
		})
	}
	wg.Wait()
	won := -1
	for i, err := range got {
		switch {
		case err == nil && won < 0:
			won = i
		case !errors.Is(err, ErrPasswordLink):
			t.Errorf("%d: %v", i, err)
		}
	}
	if won < 0 || ended[won] != 2 {
		t.Fatalf("%v %v", got, ended)
	}
	if s.opens(one) || s.opens(two) || !s.opens(own) {
		t.Error("Bo's sessions end, and nobody else's")
	}
	if _, err := s.CheckLogin(ctx, "bo@example.com", "a new password "+string(rune('a'+won)), "1.1.1.1"); err != nil {
		t.Errorf("the new one: %v", err)
	}
	if _, err := s.CheckLogin(ctx, "bo@example.com", "an old password", "1.1.1.1"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("the old one: %v", err)
	}
}

// TestPasswordLinkEnds: by time, by a newer one of the same kind, when it is withdrawn, with a new password and
// with the account. One that somebody asked for on the sign-in page does not end an admin's, nor the other way.
func TestPasswordLinkEnds(t *testing.T) {
	s, st, cfg := newService(t)
	ctx := context.Background()
	ada, _ := setupOwner(t, s)
	now := time.Now()
	s.now = func() time.Time { return now }
	bo := person(t, s, "bo@example.com", "an old password")
	works := func(secret string) error { _, err := s.OpenPasswordLink(ctx, secret, "1.1.1.1"); return err }
	is := func(what string, want error, secret string) {
		t.Helper()
		if err := works(secret); !errors.Is(err, want) || want == nil && err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}

	made, asked := link(t, s, bo, ada.User), link(t, s, bo, nil)
	is("an admin's beside one that was asked for", nil, made)
	is("the one that was asked for", nil, asked)
	again := link(t, s, bo, nil)
	is("the older one that was asked for", ErrPasswordLink, asked)
	is("an admin's after the second request", nil, made)
	newer := link(t, s, bo, ada.User)
	is("the admin's older one", ErrPasswordLink, made)
	is("the asked one after the admin's second", nil, again)
	if l, err := s.PasswordLinks(ctx, st, bo.ID, ada.User.ID); err != nil || len(l[bo.ID]) != 2 || len(l) != 1 {
		t.Errorf("%+v %v", l, err)
	}

	if err := st.Tx(ctx, func(tx store.Tx) error {
		n, err := s.EndPasswordLinks(ctx, tx, bo.ID)
		if n != 2 {
			t.Errorf("%d ended", n)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	is("withdrawn", ErrPasswordLink, newer)
	is("withdrawn too", ErrPasswordLink, again)

	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.password.link_ttl", int64(time.Hour/time.Millisecond), "")
	late := link(t, s, bo, ada.User)
	now = now.Add(59 * time.Minute)
	is("just before its end", nil, late)
	now = now.Add(time.Minute)
	is("at its end", ErrPasswordLink, late)
	if _, _, err := s.UsePasswordLink(ctx, late, "a new password", "1.1.1.1"); !errors.Is(err, ErrPasswordLink) {
		t.Errorf("used at its end: %v", err)
	}

	// Links that ran out stay in the table for days. However many there are, those that work are found.
	if err := st.Tx(ctx, func(tx store.Tx) error {
		for range 700 { // more than one page
			_, id := domain.NewSecret(domain.TokenPassword)
			if err := tx.PutRecord(ctx, &store.Record{Kind: KindPasswordLink, ID: id, Scope: "user", ScopeID: bo.ID, Data: []byte(`{"expiresAt":"2026-01-01T00:00:00Z"}`)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	older := link(t, s, bo, ada.User)
	open := link(t, s, bo, ada.User)
	is("replaced, among many that ran out", ErrPasswordLink, older)
	asked = link(t, s, bo, nil)
	if l, err := s.PasswordLinks(ctx, st, bo.ID); err != nil || len(l[bo.ID]) != 2 {
		t.Errorf("two work, and the list has %d: %v", len(l[bo.ID]), err)
	}

	in, _ := signIn(t, s, bo, "")
	if _, err := s.ChangePassword(ctx, in, "an old password", "a new password", false, Meta{}); err != nil {
		t.Fatal(err)
	}
	is("after a new password", ErrPasswordLink, open)
	is("after a new password, asked for", ErrPasswordLink, asked)

	last := link(t, s, bo, ada.User)
	if err := st.DeleteUser(ctx, bo.ID); err != nil {
		t.Fatal(err)
	}
	is("of somebody who is gone", ErrPasswordLink, last)
}

// TestPasswordLinkOutlivesNoRight: an admin's link ends when they could not make it any more: they lost the
// role, were disabled or deleted, or the person became an admin, whom only the owner helps.
func TestPasswordLinkOutlivesNoRight(t *testing.T) {
	s, st, _ := newService(t)
	ctx := context.Background()
	ada, _ := setupOwner(t, s)
	eve, bo := person(t, s, "eve@example.com", "an old password"), person(t, s, "bo@example.com", "an old password")
	put := func(u *domain.User, role domain.InstanceRole, off bool) {
		t.Helper()
		u.Role, u.DisabledAt = role, nil
		if at := time.Now(); off {
			u.DisabledAt = &at
		}
		if err := st.UpdateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(what, secret string) {
		t.Helper()
		if _, _, err := s.UsePasswordLink(ctx, secret, "a new password", "1.1.1.1"); !errors.Is(err, ErrPasswordLink) {
			t.Errorf("%s: %v", what, err)
		}
	}
	works := func(what, secret string) {
		t.Helper()
		if _, err := s.OpenPasswordLink(ctx, secret, "1.1.1.1"); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}

	put(eve, domain.InstanceAdmin, false)
	eves := link(t, s, bo, eve)
	works("Eve is an admin", eves)
	put(eve, domain.InstanceUser, false)
	refused("Eve is none any more", eves)
	put(eve, domain.InstanceAdmin, true)
	refused("Eve is disabled", eves)
	put(eve, domain.InstanceAdmin, false)
	put(bo, domain.InstanceAdmin, false)
	refused("Bo is an admin too", eves)
	works("the owner's for an admin", link(t, s, bo, ada.User))
	works("one that Bo asked for", link(t, s, bo, nil))

	put(bo, domain.InstanceUser, false)
	eves = link(t, s, bo, eve)
	s.PasswordCounts = func(context.Context, *domain.User) error { put(eve, domain.InstanceUser, false); return nil } // while the new password is hashed
	refused("Eve lost the role between the two", eves)
	s.PasswordCounts = nil
	put(eve, domain.InstanceAdmin, false)
	works("nothing was used up", eves)
	if err := st.DeleteUser(ctx, eve.ID); err != nil {
		t.Fatal(err)
	}
	refused("Eve is deleted", eves)
	if _, err := s.CheckLogin(ctx, "bo@example.com", "an old password", "1.1.1.1"); err != nil {
		t.Errorf("the old password: %v", err)
	}
}

// TestPasswordLinkGuesses: wrong links pause the address they come from, and only that. A disabled person's
// link says so and sets nothing.
func TestPasswordLinkGuesses(t *testing.T) {
	s, st, cfg := newService(t)
	ctx := context.Background()
	ada, _ := setupOwner(t, s)
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.login.max_failures", 3, "")
	bo := person(t, s, "bo@example.com", "an old password")
	secret := link(t, s, bo, ada.User)
	pat, _ := domain.NewSecret(domain.TokenPersonal)
	other, _ := domain.NewSecret(domain.TokenPassword)
	for _, wrong := range []string{"nonsense", pat, other} {
		if _, err := s.OpenPasswordLink(ctx, wrong, "6.6.6.6"); !errors.Is(err, ErrPasswordLink) {
			t.Errorf("%.12s: %v", wrong, err)
		}
	}
	var pause *RateLimitError
	if _, err := s.OpenPasswordLink(ctx, secret, "6.6.6.6"); !errors.As(err, &pause) || err.Error() != "There were too many wrong password links. Try again in 15 minutes." {
		t.Errorf("after three wrong ones: %v", err)
	}
	if _, _, err := s.UsePasswordLink(ctx, secret, "a new password", "6.6.6.6"); !errors.As(err, &pause) {
		t.Errorf("used after three wrong ones: %v", err)
	}
	if _, err := s.OpenPasswordLink(ctx, secret, "7.7.7.7"); err != nil {
		t.Errorf("from elsewhere: %v", err)
	}
	at := time.Now()
	bo.DisabledAt = &at
	if err := st.UpdateUser(ctx, bo); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UsePasswordLink(ctx, secret, "a new password", "7.7.7.7"); !errors.Is(err, ErrDisabled) {
		t.Errorf("disabled: %v", err)
	}
}

// TestChangePassword: it takes the one they have. The other browsers go unless they are to stay, and this one
// goes on with a new cookie, so that a copy of the old one opens nothing.
func TestChangePassword(t *testing.T) {
	s, st, _ := newService(t)
	ctx := context.Background()
	ada, own := setupOwner(t, s)
	_, other := signIn(t, s, ada.User, "")
	told := 0
	s.SignedOut = func(context.Context, store.Tx, string) error { told++; return nil }

	for what, try := range map[string]struct {
		current, password string
		want              error
	}{
		"a wrong one":      {"a guess", "a new password", ErrWrongPassword},
		"none":             {"", "a new password", ErrWrongPassword},
		"the same again":   {adasPassword, adasPassword, ErrWeakPassword},
		"a common one":     {adasPassword, "password1", ErrWeakPassword},
		"her name":         {adasPassword, "ada-1815", ErrWeakPassword},
		"one far too long": {adasPassword, strings.Repeat("x", 2000), ErrWeakPassword},
	} {
		if _, err := s.ChangePassword(ctx, ada, try.current, try.password, false, Meta{}); !errors.Is(err, try.want) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if !s.opens(own) || !s.opens(other) || told != 0 {
		t.Error("a refused change ended something")
	}

	c, err := s.ChangePassword(ctx, ada, adasPassword, "a new password", true, Meta{IP: "1.1.1.1"})
	if err != nil || c.Ended != 0 || c.First || c.Principal.Session.Provider != "" || told != 0 {
		t.Fatalf("%+v %v %d", c, err, told)
	}
	if s.opens(own) || !s.opens(c.Cookie) || !s.opens(other) {
		t.Error("kept: the old cookie of this browser is dead, the new one and the other browser open")
	}
	if _, err := s.ChangePassword(ctx, ada, "a new password", "another password", false, Meta{}); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("from the session that was replaced: %v", err)
	}
	last := c.Cookie
	c, err = s.ChangePassword(ctx, c.Principal, "a new password", "another password", false, Meta{})
	if err != nil || c.Ended != 1 || told != 1 {
		t.Fatalf("%+v %v %d", c, err, told)
	}
	if s.opens(last) || s.opens(other) || !s.opens(c.Cookie) {
		t.Error("not kept: only the new cookie opens")
	}

	// A token has no browser, and nothing to renew.
	_, browser := signIn(t, s, ada.User, "")
	c, err = s.ChangePassword(ctx, &Principal{User: ada.User, Token: &domain.Token{ID: "tok_x"}}, "another password", "the last password", false, Meta{})
	if err != nil || c.Cookie != "" || c.Ended != 2 || s.opens(browser) {
		t.Errorf("%+v %v", c, err)
	}
	u, err := st.GetUser(ctx, ada.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := verifyPassword("the last password", u.PasswordHash, s.params()); !ok {
		t.Error("the last one is not hers")
	}
}

// TestChangePasswordGuesses: whoever sits in a session that is not theirs is stopped after a few guesses, and
// cannot keep the person from changing it in their own.
func TestChangePasswordGuesses(t *testing.T) {
	s, _, cfg := newService(t)
	ctx := context.Background()
	ada, _ := setupOwner(t, s)
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.login.max_failures", 3, "")
	stolen, _ := signIn(t, s, ada.User, "")
	guess := func(p *Principal) error {
		_, err := s.ChangePassword(ctx, p, "a guess", "a new password", false, Meta{})
		return err
	}
	var pause *RateLimitError
	for range 3 {
		if err := guess(stolen); !errors.Is(err, ErrWrongPassword) {
			t.Fatal(err)
		}
	}
	if _, err := s.ChangePassword(ctx, stolen, adasPassword, "a new password", false, Meta{}); !errors.As(err, &pause) {
		t.Errorf("the right one after three guesses: %v", err)
	}
	// Sessions through the main instance count as one: whoever runs it opens as many as they like.
	through := func() *Principal {
		p, _, err := s.OpenMainSession(ctx, s.st, ada.User, time.Now(), Meta{})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for range 3 {
		if err := guess(through()); !errors.Is(err, ErrWrongPassword) {
			t.Fatal(err)
		}
	}
	if err := guess(through()); !errors.As(err, &pause) {
		t.Errorf("a fourth session through the main instance: %v", err)
	}
	if err := s.Confirm(ctx, ada.User, adasPassword); !errors.As(err, &pause) {
		t.Errorf("and they are the guesses of the confirmation too: %v", err)
	}
	if _, err := s.ChangePassword(ctx, ada, adasPassword, "a new password", false, Meta{}); err != nil {
		t.Errorf("the person themselves: %v", err)
	}
}

// TestFirstPassword: whoever has none sets one right after they signed in, in that browser. The word of the
// main instance, an old session and a token are not enough.
func TestFirstPassword(t *testing.T) {
	s, _, cfg := newService(t)
	ctx := context.Background()
	setupOwner(t, s)
	now := time.Now()
	s.now = func() time.Time { return now }
	bo := person(t, s, "bo@example.com", "")
	if _, err := s.CheckLogin(ctx, "bo@example.com", "", "1.1.1.1"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("an empty one opens it: %v", err)
	}
	first := func(p *Principal) (*PasswordChange, error) {
		return s.ChangePassword(ctx, p, "", "a first password", false, Meta{})
	}
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "peers.signin.admins", "allow", "")
	main, _, err := s.OpenMainSession(ctx, s.st, bo, now, Meta{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first(main); !errors.Is(err, ErrConfirm) {
		t.Errorf("through the main instance: %v", err)
	}
	if _, err := first(&Principal{User: bo, Token: &domain.Token{ID: "tok_x"}}); !errors.Is(err, ErrBrowserOnly) {
		t.Errorf("a token: %v", err)
	}
	p, _ := signIn(t, s, bo, "sso_x")
	now = now.Add(16 * time.Minute)
	if _, err := first(p); !errors.Is(err, ErrSignInAgain) {
		t.Errorf("a browser that was left open: %v", err)
	}
	p, _ = signIn(t, s, bo, "sso_x")
	p.Session.CreatedAt = now // the store's clock is the real one
	c, err := first(p)
	if err != nil || !c.First || c.Ended != 2 || c.Principal.Session.Provider != "sso_x" {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := s.CheckLogin(ctx, "bo@example.com", "a first password", "1.1.1.1"); err != nil {
		t.Errorf("%v", err)
	}
	if _, err := first(c.Principal); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("a second first one: %v", err)
	}
}

// TestNewPasswordStartsAnew: whoever locked themselves out of the sign-in with old guesses gets in with the new
// password at once, also when it was set by another process on the server's host.
func TestNewPasswordStartsAnew(t *testing.T) {
	s, st, cfg := newService(t)
	ctx := context.Background()
	ada, own := setupOwner(t, s)
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.login.max_failures", 3, "")
	var pause *RateLimitError
	for range 3 {
		_, _ = s.CheckLogin(ctx, "ada@example.com", "a guess", "1.1.1.1")
	}
	if _, err := s.CheckLogin(ctx, "ada@example.com", adasPassword, "1.1.1.1"); !errors.As(err, &pause) {
		t.Fatal(err)
	}
	host := New(Options{Store: st, Config: cfg})
	if _, err := host.ResetPassword(ctx, ada.User, "ada.lovelace"); err != nil {
		t.Fatal(err)
	}
	if s.opens(own) {
		t.Error("a session outlives it")
	}
	if _, err := s.CheckLogin(ctx, "ada@example.com", "ada.lovelace", "1.1.1.1"); err != nil {
		t.Errorf("the new one: %v", err)
	}
	// What was read before it is no longer true, so it changes nothing.
	if _, err := host.ResetPassword(ctx, &domain.User{ID: ada.User.ID, PasswordHash: "x"}, "one more password"); !errors.Is(err, store.ErrConflict) {
		t.Errorf("over somebody else's change: %v", err)
	}
}

// TestSignInBesideReset: somebody signs in with the old password, and it is still being checked when the person
// sets a new one. That ended every session, so this one never opens. A hash that another sign-in only renewed
// is no new password.
func TestSignInBesideReset(t *testing.T) {
	s, st, _ := newService(t)
	ctx := context.Background()
	ada, _ := setupOwner(t, s)
	bo := person(t, s, "bo@example.com", "an old password")
	secret := link(t, s, bo, ada.User)
	between := func(f func() error) {
		s.PasswordPolicy = func(context.Context, *domain.User) error { // after the check, before the session
			s.PasswordPolicy = nil
			return f()
		}
	}
	between(func() error {
		again, err := s.HashPassword("an old password")
		if err != nil {
			return err
		}
		return st.SetPasswordHash(ctx, bo.ID, bo.PasswordHash, again)
	})
	if p, cookie, err := s.Login(ctx, "bo@example.com", "an old password", Meta{IP: "1.1.1.1"}); err != nil || p.User.ID != bo.ID || !s.opens(cookie) {
		t.Fatalf("hashed anew: %+v %v", p, err)
	}
	between(func() error { _, _, err := s.UsePasswordLink(ctx, secret, "a new password", "2.2.2.2"); return err })
	if p, cookie, err := s.Login(ctx, "bo@example.com", "an old password", Meta{IP: "1.1.1.1"}); !errors.Is(err, ErrInvalidCredentials) || p != nil || cookie != "" {
		t.Errorf("the old password after the new one: %+v %v", p, err)
	}
	if l, err := st.ListSessions(ctx, bo.ID); err != nil || len(l) != 0 {
		t.Errorf("%d sessions are left: %v", len(l), err)
	}
}

// TestLimitsCountANetwork: whoever has an IPv6 address has a whole network of them, so that counts as one.
func TestLimitsCountANetwork(t *testing.T) {
	s, _, cfg := newService(t)
	ctx := context.Background()
	setupOwner(t, s)
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.login.max_failures", 3, "")
	wrong, _ := domain.NewSecret(domain.TokenPassword)
	for what, try := range map[string]func(ip string) error{
		"sign-in": func(ip string) error { _, err := s.CheckLogin(ctx, "ada@example.com", "a guess", ip); return err },
		"link":    func(ip string) error { _, err := s.OpenPasswordLink(ctx, wrong, ip); return err },
		"mail":    s.AskPasswordMail,
	} {
		var pause *RateLimitError
		for _, ip := range []string{"2001:db8::1", "2001:db8::2", "2001:db8::3"} {
			if err := try(ip); errors.As(err, &pause) {
				t.Errorf("%s from %s: %v", what, ip, err)
			}
		}
		if err := try("2001:db8::4"); !errors.As(err, &pause) {
			t.Errorf("%s: a fourth address of the same network: %v", what, err)
		}
		if err := try("2001:db8:0:1::1"); errors.As(err, &pause) {
			t.Errorf("%s: another network: %v", what, err)
		}
	}
}

// TestSignInSaysNothing: an address nobody has, an account without a password and a wrong password get the same
// answer for the same work, also where the hash is from before the settings were raised.
func TestSignInSaysNothing(t *testing.T) {
	s, _, cfg := newService(t)
	ctx := context.Background()
	setupOwner(t, s)                                                                        // hers is a cheap hash
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.argon2.memory", 64*1024, "") // so that the hashing is most of it
	person(t, s, "bo@example.com", "")
	hash, err := s.HashPassword("something else")
	if err != nil {
		t.Fatal(err)
	}
	cal := &domain.User{ID: domain.NewID(domain.PrefixUser), Email: "cal@example.com", Name: "Cal", Role: domain.InstanceUser, PasswordHash: hash}
	if err := s.st.CreateUser(ctx, cal); err != nil {
		t.Fatal(err)
	}
	took := map[string]time.Duration{}
	for _, who := range []string{"cal@example.com", "bo@example.com", "nobody@example.com", "ada@example.com"} {
		for range 3 {
			start := time.Now()
			if _, err := s.CheckLogin(ctx, who, "a wrong password", "1.1.1.1"); err == nil || err.Error() != ErrInvalidCredentials.Error() {
				t.Fatalf("%s: %v", who, err)
			}
			if d := time.Since(start); took[who] == 0 || d < took[who] {
				took[who] = d
			}
		}
	}
	for who, d := range took { // without the hashing it would be a hundredth
		if d < took["cal@example.com"]/5 {
			t.Errorf("%s: answered in %s, a wrong password in %s", who, d, took["cal@example.com"])
		}
	}
}

// TestPasswordMailPause: one mail for an account in auth.password.mail_every, whoever asks, and fewer and fewer
// while nobody uses a link. A limit for whoever asks for many.
func TestPasswordMailPause(t *testing.T) {
	s, _, cfg := newService(t)
	bo := person(t, s, "bo@example.com", "an old password")
	now := time.Now()
	s.now = func() time.Time { return now }
	_ = cfg.Set(config.Ref{Scope: config.ScopeInstance}, "auth.login.max_failures", 3, "")
	if !s.PasswordMailDue("usr_a") || s.PasswordMailDue("usr_a") || !s.PasswordMailDue("usr_b") {
		t.Error("the first is due, the second is not, somebody else's is")
	}
	now = now.Add(5 * time.Minute)
	if !s.PasswordMailDue("usr_a") {
		t.Error("due again after the pause")
	}
	sent := 0
	for range 2 * 24 * 12 { // a stranger asks every five minutes for two days
		if s.PasswordMailDue(bo.ID) {
			sent++
		}
		now = now.Add(5 * time.Minute)
	}
	if sent != 10 {
		t.Errorf("%d mails in two days", sent)
	}
	if _, _, err := s.UsePasswordLink(context.Background(), link(t, s, bo, nil), "a new password", "1.1.1.1"); err != nil {
		t.Fatal(err)
	}
	if !s.PasswordMailDue(bo.ID) || s.PasswordMailDue(bo.ID) {
		t.Error("they used one, so the next is due at once, and then it begins anew")
	}
	for range 3 {
		if err := s.AskPasswordMail("6.6.6.6"); err != nil {
			t.Fatal(err)
		}
	}
	var pause *RateLimitError
	if err := s.AskPasswordMail("6.6.6.6"); !errors.As(err, &pause) {
		t.Errorf("a fourth: %v", err)
	}
	if err := s.AskPasswordMail("7.7.7.7"); err != nil {
		t.Errorf("from elsewhere: %v", err)
	}
}
