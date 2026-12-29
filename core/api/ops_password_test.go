package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// A new password over the API (D435). What needs a clock or two at the same moment is in core/auth/reset_test.go.

const newPassword = "a new long password"

// mailbox is a mail server that keeps what it is sent.
type mailbox struct {
	mu     sync.Mutex
	got    []string // the address, a line end, the mail
	refuse atomic.Bool
}

func (h *harness) mailbox() *mailbox {
	h.t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = l.Close() })
	host, port, _ := net.SplitHostPort(l.Addr().String())
	n, _ := strconv.Atoi(port)
	h.set("notify.smtp.host", host)
	h.set("notify.smtp.port", n)
	h.set("notify.smtp.tls", "none")
	h.set("notify.smtp.from", "Kild <kild@example.com>")
	m := &mailbox{}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go m.serve(conn)
		}
	}()
	return m
}

func (m *mailbox) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	say := func(s string) { _, _ = io.WriteString(conn, s+"\r\n") }
	say("220 mailbox")
	to := ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch cmd := strings.ToUpper(line); {
		case strings.HasPrefix(cmd, "RCPT TO") && m.refuse.Load():
			say("550 no such user")
		case strings.HasPrefix(cmd, "RCPT TO"):
			to = strings.Trim(strings.Fields(line[8:])[0], "<>")
			say("250 ok")
		case strings.HasPrefix(cmd, "DATA"):
			say("354 go on")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			m.mu.Lock()
			m.got = append(m.got, to+"\n"+strings.NewReplacer("=\r\n", "", "=3D", "=").Replace(b.String()))
			m.mu.Unlock()
			say("250 ok")
		case strings.HasPrefix(cmd, "QUIT"):
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

// to is what email got so far.
func (m *mailbox) to(email string) (out []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.got {
		if to, mail, _ := strings.Cut(s, "\n"); to == email {
			out = append(out, mail)
		}
	}
	return out
}

var linkIn = regexp.MustCompile(`https?://\S+/reset#token=(kild_pwd_\w+)`)

// passwordless adds somebody who came in with another provider and has no password.
func (h *harness) passwordless(email string) *domain.User {
	h.t.Helper()
	u := &domain.User{ID: domain.NewID(domain.PrefixUser), Email: email, Name: "Cal", Role: domain.InstanceUser}
	if err := h.st.CreateUser(context.Background(), u); err != nil {
		h.t.Fatal(err)
	}
	return u
}

func (h *harness) id(email string) string {
	h.t.Helper()
	u, err := h.st.GetUserByEmail(context.Background(), email)
	if err != nil {
		h.t.Fatal(email, err)
	}
	return u.ID
}

func (c *client) cookie(name string) string {
	u, _ := url.Parse(c.h.srv.URL)
	for _, k := range c.hc.Jar.Cookies(u) {
		if k.Name == name {
			return k.Value
		}
	}
	return ""
}

func (c *client) pat() string {
	c.h.t.Helper()
	var tok struct{ Secret string }
	c.ok("POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "laptop", "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &tok)
	return tok.Secret
}

type passwordLink struct {
	URL       string
	ExpiresAt time.Time
}

func (l passwordLink) token() string { return linkIn.FindStringSubmatch(l.URL)[1] }

// TestPasswordChange: with the old one. The other browsers and what they have open end, this one goes on with
// another cookie, tokens stay, and the person is told.
func TestPasswordChange(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	h.set("live.auth.recheck", 1000)
	bo := h.user(owner, "bo@example.com", "user")
	other := h.client()
	signs := map[string]string{"email": "bo@example.com", "password": password}
	other.ok("POST", "/v1/session", signs, nil)
	live := other.dial()
	tok, copied := bo.pat(), bo.cookie(auth.CookieName)

	bo.fails(http.StatusForbidden, "wrong_password", "POST", "/v1/me/password", map[string]any{"current": "a guess", "password": newPassword})
	bo.fails(http.StatusForbidden, "wrong_password", "POST", "/v1/me/password", map[string]any{"password": newPassword})
	if p := bo.fails(http.StatusUnprocessableEntity, "weak_password", "POST", "/v1/me/password", map[string]any{"current": password, "password": "password1"}); !strings.Contains(p.Detail, "one of the most used passwords") || !strings.Contains(p.Detail, "a few words") {
		t.Errorf("%+v", p)
	}
	h.client().fails(http.StatusUnauthorized, "", "POST", "/v1/me/password", map[string]any{"current": password, "password": newPassword})
	var few struct{ Secret string }
	bo.ok("POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "ci", "scopes": []string{"read"}, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &few)
	h.bearer(few.Secret).fails(http.StatusForbidden, "forbidden", "POST", "/v1/me/password", map[string]any{"current": password, "password": newPassword}) // nor does it use up a try

	var out struct{ Ended int }
	bo.ok("POST", "/v1/me/password", map[string]any{"current": password, "password": newPassword, "keepSessions": true}, &out)
	if out.Ended != 0 || bo.cookie(auth.CookieName) == copied {
		t.Errorf("kept: %+v", out)
	}
	other.ok("GET", "/v1/session", nil, nil)
	h.bearer(copied).fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	bo.ok("POST", "/v1/me/password", map[string]any{"current": newPassword, "password": password}, &out)
	if out.Ended != 1 {
		t.Errorf("%+v", out)
	}
	bo.ok("GET", "/v1/session", nil, nil)
	other.fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	closes(t, live.conn)
	h.bearer(tok).ok("GET", "/v1/session", nil, nil)

	// A token changes it too, and ends every browser.
	h.bearer(tok).ok("POST", "/v1/me/password", map[string]any{"current": password, "password": newPassword}, &out)
	if out.Ended != 1 {
		t.Errorf("%+v", out)
	}
	bo.fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	h.client().fails(http.StatusUnauthorized, "invalid_credentials", "POST", "/v1/session", signs)
	bo.ok("POST", "/v1/session", map[string]string{"email": "bo@example.com", "password": newPassword}, nil)
	if !bo.told("Your password was changed") || owner.told("Your password was changed") {
		t.Error("the person is told, and nobody else")
	}
	if l := owner.audited("action=auth.password_changed"); len(l) != 3 || l[0].ActorID != h.id("bo@example.com") {
		t.Errorf("%+v", l)
	}
	if l := owner.audited("action=auth.password_change_failed"); len(l) != 2 {
		t.Errorf("%+v", l)
	}
}

// TestFirstPasswordOverTheAPI: whoever came in with another provider sets one in the browser, and the page
// knows that they have none.
func TestFirstPasswordOverTheAPI(t *testing.T) {
	h := newHarness(t)
	h.setupOwner()
	cal := h.passwordless("cal@example.com")
	_, secret, err := h.api.Auth.OpenSession(context.Background(), h.st, cal, auth.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	c := h.client()
	u, _ := url.Parse(h.srv.URL)
	c.hc.Jar.SetCookies(u, []*http.Cookie{{Name: auth.CookieName, Value: secret, Path: "/"}})
	var s struct {
		HasPassword        bool
		FirstPasswordUntil time.Time
	}
	if c.ok("GET", "/v1/session", nil, &s); s.HasPassword || time.Until(s.FirstPasswordUntil) < 14*time.Minute {
		t.Errorf("%+v", s)
	}
	tok := c.pat()
	h.bearer(tok).fails(http.StatusForbidden, "browser_only", "POST", "/v1/me/password", map[string]any{"password": newPassword})
	h.set("auth.password.first_within", 60_000)
	c.ok("POST", "/v1/me/password", map[string]any{"password": newPassword}, nil)
	s.FirstPasswordUntil = time.Time{}
	if c.ok("GET", "/v1/session", nil, &s); !s.HasPassword || !s.FirstPasswordUntil.IsZero() || !c.told("Your account has a password now") {
		t.Errorf("%+v", s)
	}
	h.client().ok("POST", "/v1/session", map[string]string{"email": "cal@example.com", "password": newPassword}, nil)
}

// TestPasswordLinkByAnAdmin: the admin sees the link once and never the password. The person sets it, and every
// browser they had is signed out. Nobody makes one for themselves, for the owner or, short of the owner, for
// another admin.
func TestPasswordLinkByAnAdmin(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	h.set("live.auth.recheck", 0)
	eve := h.user(owner, "eve@example.com", "admin")
	h.user(owner, "dan@example.com", "admin")
	bo := h.user(owner, "bo@example.com", "user")
	tok, live := bo.pat(), bo.dial()
	path := func(email string) string { return "/v1/team/users/" + h.id(email) + "/password-link" }

	bo.fails(http.StatusForbidden, "forbidden", "POST", path("dan@example.com"), map[string]any{})
	eve.fails(http.StatusConflict, "self_change", "POST", path("eve@example.com"), map[string]any{})
	eve.fails(http.StatusForbidden, "", "POST", path("dan@example.com"), map[string]any{})
	if p := eve.fails(http.StatusForbidden, "owner_protected", "POST", path("ada@example.com"), map[string]any{}); !strings.Contains(p.Detail, "sudo kild password reset") {
		t.Errorf("%+v", p)
	}
	owner.ok("POST", path("dan@example.com"), map[string]any{}, nil)
	eve.fails(http.StatusConflict, "no_password_mail", "POST", path("bo@example.com"), map[string]any{"send": true})
	eve.fails(http.StatusNotFound, "", "POST", "/v1/team/users/usr_nobody/password-link", map[string]any{})

	var l passwordLink
	res := eve.do("POST", path("bo@example.com"), map[string]any{}, &l, "Idempotency-Key: once")
	if res.StatusCode != http.StatusCreated || res.Header.Get("Cache-Control") != "no-store" || !strings.HasPrefix(l.URL, h.srv.URL+"/reset#token=kild_pwd_") || time.Until(l.ExpiresAt) < 23*time.Hour {
		t.Fatalf("%d %v %+v", res.StatusCode, res.Header, l)
	}
	var again passwordLink
	if eve.ok("POST", path("bo@example.com"), map[string]any{}, &again, "Idempotency-Key: once"); again.URL == l.URL {
		t.Error("the answer with the link was kept")
	}
	until := func() bool {
		var l struct {
			Items []struct {
				Email             string
				PasswordLinkUntil *time.Time
			}
		}
		eve.ok("GET", "/v1/team/users", nil, &l)
		for _, u := range l.Items {
			if u.Email == "bo@example.com" {
				return u.PasswordLinkUntil != nil
			}
		}
		return false
	}
	if !until() {
		t.Error("the list of people does not show it")
	}
	anon := h.client()
	anon.fails(http.StatusNotFound, "password_link_gone", "POST", "/v1/password-links/inspect", map[string]any{"token": l.token()}) // replaced
	eve.ok("DELETE", path("bo@example.com"), nil, nil)
	anon.fails(http.StatusNotFound, "password_link_gone", "POST", "/v1/password-links/use", map[string]any{"token": again.token(), "password": newPassword})
	if until() {
		t.Error("a withdrawn one is still shown")
	}

	eve.ok("POST", path("bo@example.com"), map[string]any{}, &l)
	var v struct {
		Email, Name, MadeBy string
		HasPassword         bool
	}
	if anon.ok("POST", "/v1/password-links/inspect", map[string]any{"token": l.token()}, &v); v.Email != "bo@example.com" || v.MadeBy == "" || !v.HasPassword {
		t.Errorf("%+v", v)
	}
	anon.fails(http.StatusUnprocessableEntity, "weak_password", "POST", "/v1/password-links/use", map[string]any{"token": l.token(), "password": "bo-2026"})
	bo.ok("GET", "/v1/session", nil, nil)
	var used struct {
		Email string
		Ended int
	}
	if anon.ok("POST", "/v1/password-links/use", map[string]any{"token": l.token(), "password": newPassword}, &used); used.Email != "bo@example.com" || used.Ended != 1 {
		t.Errorf("%+v", used)
	}
	anon.fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil) // they prove it at the form
	bo.fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	closes(t, live.conn) // at once, though nothing is looked at again by itself
	h.bearer(tok).ok("GET", "/v1/session", nil, nil)
	anon.fails(http.StatusNotFound, "password_link_gone", "POST", "/v1/password-links/use", map[string]any{"token": l.token(), "password": "one more long password"})
	bo.ok("POST", "/v1/session", map[string]string{"email": "bo@example.com", "password": newPassword}, nil)
	if !bo.told("Your password was reset") {
		t.Error("the person does not hear it")
	}

	eve.ok("POST", path("bo@example.com"), map[string]any{}, &l)
	person := strings.TrimSuffix(path("bo@example.com"), "/password-link")
	eve.ok("PATCH", person, map[string]any{"disabled": true}, nil)
	eve.fails(http.StatusConflict, "user_disabled", "POST", path("bo@example.com"), map[string]any{})
	eve.ok("PATCH", person, map[string]any{"disabled": false}, nil)
	anon.fails(http.StatusNotFound, "password_link_gone", "POST", "/v1/password-links/inspect", map[string]any{"token": l.token()}) // it does not come back with the account

	var log struct{ Items []json.RawMessage }
	owner.ok("GET", "/v1/audit?target="+h.id("bo@example.com"), nil, &log)
	text, _ := json.Marshal(log)
	for _, want := range []string{"auth.password_link_created", "auth.password_link_revoked", "auth.password_reset", "a link that "} {
		if !strings.Contains(string(text), want) {
			t.Errorf("%s is not in the log", want)
		}
	}
	if strings.Contains(string(text), "kild_pwd_") || strings.Contains(string(text), newPassword) {
		t.Error("the log has a secret in it")
	}
}

// TestForgottenPassword: the page answers the same for every address, and the mail goes to the address of the
// account only, with a link to the address that is set and to no other. Admins and the owner get none by mail:
// an admin who reads that mail would be another admin, or own this Kild.
func TestForgottenPassword(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	bo := h.user(owner, "bo@example.com", "user")
	h.user(owner, "off@example.com", "user")
	h.user(owner, "dan@example.com", "admin")
	h.passwordless("cal@example.com")
	anon := h.client()
	const ask = "/v1/password-links/request"
	mails := func() bool {
		var v struct{ PasswordMail bool }
		anon.ok("GET", "/v1/sso", nil, &v)
		return v.PasswordMail
	}
	if p := anon.fails(http.StatusConflict, "no_password_mail", "POST", ask, map[string]any{"email": "bo@example.com"}); mails() || !strings.Contains(p.Detail, "notify.smtp.host") {
		t.Errorf("%+v", p)
	}
	box := h.mailbox()
	anon.fails(http.StatusConflict, "no_password_mail", "POST", ask, map[string]any{"email": "bo@example.com"}) // no address for the link yet
	h.set("server.public_url", h.srv.URL)
	h.set("notify.smtp.from", "")
	if p := anon.fails(http.StatusConflict, "no_password_mail", "POST", ask, map[string]any{"email": "bo@example.com"}); mails() || !strings.Contains(p.Detail, "notify.smtp.from") {
		t.Errorf("without a sender: %+v", p)
	}
	h.set("notify.smtp.from", "Kild <kild@example.com>")
	if !mails() {
		t.Error("the page is not told that it can ask")
	}
	h.set("auth.login.max_failures", 100)
	owner.ok("PATCH", "/v1/team/users/"+h.id("off@example.com"), map[string]any{"disabled": true}, nil)

	answers := map[string][]string{}
	for _, email := range []string{"nobody@example.com", "bo@example.com", "cal@example.com", "off@example.com", "dan@example.com", "ada@example.com", "not an address"} {
		res := anon.do("POST", ask, map[string]any{"email": email}, nil, "X-Forwarded-Host: evil.example", "X-Forwarded-Proto: https")
		body, _ := io.ReadAll(res.Body)
		answer := fmt.Sprintf("%d %q %q", res.StatusCode, body, slices.Sorted(maps.Keys(res.Header)))
		answers[answer] = append(answers[answer], email)
	}
	for answer := range answers {
		if len(answers) != 1 || !strings.HasPrefix(answer, `202 ""`) {
			t.Errorf("not the same answer for everybody: %v", answers)
		}
	}
	eventually(t, "five mails", func() bool {
		for _, email := range []string{"bo@example.com", "cal@example.com", "off@example.com", "dan@example.com", "ada@example.com"} {
			if len(box.to(email)) != 1 {
				return false
			}
		}
		return true
	})
	mail := box.to("bo@example.com")[0]
	if !strings.Contains(mail, h.srv.URL+"/reset#token=") || strings.Contains(mail, "evil.example") {
		t.Errorf("%s", mail)
	}
	for email, why := range map[string]string{"cal@example.com": "has no password", "off@example.com": "is disabled", "dan@example.com": "Ask the owner for one.", "ada@example.com": "sudo kild password reset"} {
		if m := box.to(email)[0]; linkIn.MatchString(m) || !strings.Contains(m, why) {
			t.Errorf("%s: %s", email, m)
		}
	}
	if len(box.to("nobody@example.com"))+len(box.to("not an address")) != 0 {
		t.Error("a mail to nobody")
	}

	// A second request within the pause sends nothing, and leaves the first link as it is.
	anon.ok("POST", ask, map[string]any{"email": "BO@example.com "}, nil)
	h.set("auth.password.mail_every", 24*3_600_000)
	anon.ok("POST", ask, map[string]any{"email": "bo@example.com"}, nil)
	secret := linkIn.FindStringSubmatch(mail)[1]
	var v struct{ MadeBy string }
	if anon.ok("POST", "/v1/password-links/inspect", map[string]any{"token": secret}, &v); v.MadeBy != "" {
		t.Errorf("%+v", v)
	}
	anon.ok("POST", "/v1/password-links/use", map[string]any{"token": secret, "password": newPassword}, nil)
	bo.fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	eventually(t, "the mail about it", func() bool {
		l := box.to("bo@example.com")
		return len(l) == 2 && strings.Contains(l[1], "Your password was reset")
	})

	// An admin's link goes by mail too. When it does not arrive, it is no longer valid.
	path := "/v1/team/users/" + h.id("bo@example.com") + "/password-link"
	var l passwordLink
	if owner.ok("POST", path, map[string]any{"send": true}, &l); l.URL != "" || l.ExpiresAt.IsZero() {
		t.Errorf("the admin gets the link that was mailed: %+v", l)
	}
	if got := box.to("bo@example.com"); len(got) != 3 || !linkIn.MatchString(got[2]) || !strings.Contains(got[2], "Ada made this link for you.") {
		t.Errorf("%v", got)
	}
	if p := owner.fails(http.StatusConflict, "no_password_mail", "POST", "/v1/team/users/"+h.id("dan@example.com")+"/password-link", map[string]any{"send": true}); !strings.Contains(p.Detail, "Every admin can change where the mail of this Kild goes") {
		t.Errorf("%+v", p)
	}
	links := func(email string) int {
		l, err := h.api.Auth.PasswordLinks(context.Background(), h.st, h.id(email))
		if err != nil {
			t.Fatal(err)
		}
		return len(l[h.id(email)])
	}
	owner.ok("DELETE", path, nil, nil)
	anon.ok("POST", ask, map[string]any{"email": "bo@example.com"}, nil) // they used one, so the pause is over
	eventually(t, "the link they asked for", func() bool { return len(box.to("bo@example.com")) == 4 })
	box.refuse.Store(true)
	if p := owner.fails(http.StatusBadGateway, "mail_failed", "POST", path, map[string]any{"send": true}); !strings.Contains(p.Detail, "The link was withdrawn.") {
		t.Errorf("%+v", p)
	}
	if n := links("bo@example.com"); n != 1 {
		t.Errorf("%d links: the one they have in their mailbox stays", n)
	}
	h.user(owner, "kim@example.com", "user")
	anon.ok("POST", ask, map[string]any{"email": "kim@example.com"}, nil)
	eventually(t, "the mail that does not go out", func() bool {
		return len(owner.audited("action=auth.password_link_revoked&target="+h.id("kim@example.com"))) > 0
	})
	if n := links("kim@example.com"); n != 0 {
		t.Errorf("%d links work and nobody has them", n)
	}
}

// TestForgottenPasswordLimit: whoever asks for one address after the other is stopped.
func TestForgottenPasswordLimit(t *testing.T) {
	h := newHarness(t)
	h.setupOwner()
	h.mailbox()
	h.set("server.public_url", h.srv.URL)
	h.set("auth.login.max_failures", 3)
	anon := h.client()
	for i := range 3 {
		anon.ok("POST", "/v1/password-links/request", map[string]any{"email": strconv.Itoa(i) + "@example.com"}, nil)
	}
	anon.fails(http.StatusTooManyRequests, "rate_limited", "POST", "/v1/password-links/request", map[string]any{"email": "ada@example.com"})
}

// TestPasswordsWithSSOOnly: a new password opens nothing for those who must use a provider, so nobody gets one
// or a link to one. The owner keeps theirs for emergencies, and admins do where a setting says so. The pages
// are told whom it concerns.
func TestPasswordsWithSSOOnly(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	bo := h.user(owner, "bo@example.com", "user")
	dan := h.user(owner, "dan@example.com", "admin")
	path := "/v1/team/users/" + h.id("bo@example.com") + "/password-link"
	var before passwordLink
	owner.ok("POST", path, map[string]any{}, &before)
	box := h.mailbox()
	h.set("server.public_url", h.srv.URL)
	if err := h.st.PutSSOPolicy(context.Background(), &domain.SSOPolicy{SSOOnly: true}); err != nil {
		t.Fatal(err)
	}
	bo.fails(http.StatusForbidden, "sso_only", "POST", "/v1/me/password", map[string]any{"current": password, "password": newPassword})
	owner.fails(http.StatusForbidden, "sso_only", "POST", path, map[string]any{})
	anon := h.client()
	anon.fails(http.StatusForbidden, "sso_only", "POST", "/v1/password-links/use", map[string]any{"token": before.token(), "password": newPassword})
	anon.ok("POST", "/v1/password-links/request", map[string]any{"email": "bo@example.com"}, nil)
	anon.ok("POST", "/v1/password-links/request", map[string]any{"email": "ada@example.com"}, nil)
	eventually(t, "both mails", func() bool { return len(box.to("bo@example.com")) == 1 && len(box.to("ada@example.com")) == 1 })
	if m := box.to("bo@example.com")[0]; linkIn.MatchString(m) || !strings.Contains(m, "only allows single sign-on") {
		t.Errorf("%s", m)
	}
	if m := box.to("ada@example.com")[0]; linkIn.MatchString(m) || !strings.Contains(m, "sudo kild password reset") {
		t.Errorf("%s", m)
	}
	off := func() (out string) {
		for name, c := range map[string]*client{"bo": bo, "dan": dan} {
			var s struct{ PasswordOff bool }
			if c.ok("GET", "/v1/session", nil, &s); s.PasswordOff {
				out += name + " "
			}
		}
		var l struct {
			Items []struct {
				Email       string
				PasswordOff bool
			}
		}
		owner.ok("GET", "/v1/team/users", nil, &l)
		for _, u := range l.Items {
			if u.PasswordOff {
				out += u.Email + " "
			}
		}
		f := strings.Fields(out)
		slices.Sort(f)
		return strings.Join(f, " ")
	}
	if got := off(); got != "bo bo@example.com dan dan@example.com" {
		t.Errorf("a password opens nothing for %s", got)
	}
	owner.ok("POST", "/v1/me/password", map[string]any{"current": password, "password": newPassword}, nil)
	h.set("sso.break_glass.admins", true)
	if got := off(); got != "bo bo@example.com" {
		t.Errorf("a password opens nothing for %s", got)
	}
	dan.ok("POST", "/v1/me/password", map[string]any{"current": password, "password": newPassword}, nil)
	owner.ok("POST", "/v1/team/users/"+h.id("dan@example.com")+"/password-link", map[string]any{}, nil)
	h.client().fails(http.StatusForbidden, "sso_only", "POST", "/v1/session", map[string]string{"email": "bo@example.com", "password": password})
}

// TestPasswordAndTheMainInstance: a reset ends the sessions that came through the main instance and every
// browser's note that the old password was entered. Whoever runs the main instance gets no password here.
func TestPasswordAndTheMainInstance(t *testing.T) {
	a, ada := peerHarness(t)
	b, bob := peerHarness(t)
	follow(t, b, bob, a, ada)
	a.user(ada, "boss@example.com", "user")
	boss := newBrowser().signsIn(a, "boss@example.com")
	boss.connects(b, "ada@example.com") // the owner of b, with the password they have there
	if u := boss.goes(b, startAt+"/"); u.Path != "/" {
		t.Fatalf("they confirmed, and are asked again: %s", u)
	}
	boss.at(b).fails(http.StatusForbidden, "wrong_password", "POST", "/v1/me/password", map[string]any{"current": "a guess", "password": newPassword})

	owner, err := b.st.GetUser(context.Background(), b.id("ada@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := b.api.Auth.ResetPassword(context.Background(), owner, newPassword); err != nil || n != 2 {
		t.Fatalf("%d %v", n, err) // Bob's own browser, and the one that came through a
	}
	boss.at(b).fails(http.StatusUnauthorized, "", "GET", "/v1/session", nil)
	if u := boss.goes(b, startAt+"/"); at(b, u) != "/signin/connect" {
		t.Errorf("the browser's note about the old password still counts: %s", u)
	}
	boss.at(b).fails(http.StatusUnauthorized, "invalid_credentials", "POST", "/v1/peers/main/confirm", map[string]any{"password": password})

	// The account that Eve has on b came through a, and nobody there checked its address: no link by mail, and
	// no first password on the word of a.
	bob.ok("POST", "/v1/session", map[string]string{"email": "ada@example.com", "password": newPassword}, nil)
	b.set("peers.signin.create_accounts", true)
	a.user(ada, "eve@example.com", "user")
	eve := newBrowser().signsIn(a, "eve@example.com")
	eve.goes(b, startAt+"/")
	eve.at(b).ok("POST", "/v1/peers/main/confirm", map[string]any{"create": true, "password": password}, nil)
	box := b.mailbox()
	b.set("server.public_url", b.srv.URL)
	b.client().ok("POST", "/v1/password-links/request", map[string]any{"email": "eve@example.com"}, nil)
	eventually(t, "the mail", func() bool { return len(box.to("eve@example.com")) == 1 })
	if m := box.to("eve@example.com")[0]; linkIn.MatchString(m) || !strings.Contains(m, "ask an admin to delete it") {
		t.Errorf("%s", m)
	}
	// Nor from an admin: whoever made it gets in with a new password too. First somebody asks the person.
	hers := "/v1/team/users/" + b.id("eve@example.com")
	bob.fails(http.StatusConflict, "address_not_checked", "POST", hers+"/password-link", map[string]any{})
	bob.ok("PATCH", hers, map[string]any{"addressChecked": true}, nil)
	bob.ok("POST", hers+"/password-link", map[string]any{}, nil)

	// A reset on the main instance ends what somebody has open here with their account there.
	eve.at(b).ok("GET", "/v1/session", nil, nil)
	var l passwordLink
	ada.ok("POST", "/v1/team/users/"+a.id("eve@example.com")+"/password-link", map[string]any{}, &l)
	a.client().ok("POST", "/v1/password-links/use", map[string]any{"token": l.token(), "password": newPassword}, nil)
	eventually(t, "b to hear it", func() bool { return eve.at(b).do("GET", "/v1/session", nil, nil).StatusCode == http.StatusUnauthorized })
}

// TestPasswordResetBesideTheServer: kild password reset is another process. What the owner has open on the
// server that runs beside it ends all the same, also when nothing is looked at again by itself, and they hear
// of it.
func TestPasswordResetBesideTheServer(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	h.set("live.auth.recheck", 0)
	live := owner.dial()
	u, err := h.st.GetUser(context.Background(), h.id("ada@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := auth.New(auth.Options{Store: h.st, Config: h.cfg}).ResetPassword(context.Background(), u, newPassword); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	closes(t, live.conn)
	again := h.client()
	again.ok("POST", "/v1/session", map[string]string{"email": "ada@example.com", "password": newPassword}, nil)
	eventually(t, "the owner to hear it", func() bool { return again.told("Your password was reset") })
}

// TestWellKnownChangePassword: password managers open the page to change it from /.well-known/change-password,
// and find out that the address exists because another one there does not.
func TestWellKnownChangePassword(t *testing.T) {
	h := newHarness(t, func(o *api.Options) { o.Web = fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}} })
	h.setupOwner()
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string) *http.Response {
		res, err := hc.Get(h.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res
	}
	if res := get("/.well-known/change-password"); res.StatusCode != http.StatusFound || !strings.HasPrefix(res.Header.Get("Location"), "/team?section=account") {
		t.Errorf("%d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if res := get("/.well-known/resource-that-should-not-exist-whose-status-code-should-not-be-200"); res.StatusCode != http.StatusNotFound {
		t.Errorf("%d", res.StatusCode)
	}
	if res := get("/reset"); res.Header.Get("Referrer-Policy") != "no-referrer" || !strings.Contains(res.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Errorf("%v", res.Header)
	}
}

// TestDeletedPersonsLink: with the person go their links, so that a new account with the address is not theirs.
func TestDeletedPersonsLink(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	h.user(owner, "bo@example.com", "user")
	id := h.id("bo@example.com")
	var l passwordLink
	owner.ok("POST", "/v1/team/users/"+id+"/password-link", map[string]any{}, &l)
	owner.ok("DELETE", "/v1/team/users/"+id+"?confirm=bo@example.com", nil, nil)
	h.client().fails(http.StatusNotFound, "password_link_gone", "POST", "/v1/password-links/inspect", map[string]any{"token": l.token()})
	if recs, err := h.st.ListRecords(context.Background(), store.RecordFilter{Kind: auth.KindPasswordLink}, store.Page{Limit: 5}); err != nil || len(recs.Items) != 0 {
		t.Errorf("%+v %v", recs, err)
	}
}
