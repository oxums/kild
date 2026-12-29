package parity

import (
	"net/http"
	"strings"
	"testing"
)

// P4b passwords (docs/36, D435) through the public API of one real server: somebody changes theirs, and an
// admin helps with a link that works once. The mails, the main instance and the owner's way back on the
// server itself are TestForgottenPassword and TestPasswordAndTheMainInstance in core/api and
// TestCLIPasswordResetOnHost in cmd/kild.
func TestTeamsPasswords(t *testing.T) {
	c := item(t, "teams.passwords")
	bo := newTeamsUser(t, c, "bo")
	guest, laptop := newClient(c.base), newClient(c.base)
	signIn := func(cl *client, password string) error {
		return cl.call("POST", "/v1/session", map[string]string{"email": bo.Email, "password": password}, nil)
	}
	if err := signIn(laptop, teamsPassword); err != nil {
		t.Fatal(err)
	}

	// With the one they have. The other browser is signed out, this one is not.
	const second, third = "seven quiet tractors", "eight quiet tractors"
	change := func(was, now string) map[string]any { return map[string]any{"current": was, "password": now} }
	bo.c.fails(t, 403, "wrong_password", "POST", "/v1/me/password", change("not that one", second))
	bo.c.fails(t, 422, "weak_password", "POST", "/v1/me/password", change(teamsPassword, "password123"))
	bo.c.ok(t, "POST", "/v1/me/password", change(teamsPassword, second), nil)
	bo.c.ok(t, "GET", "/v1/session", nil, nil)
	laptop.fails(t, 401, "", "GET", "/v1/session", nil)

	// An admin's link: whoever holds it sets the password once, and every browser is signed out.
	path := "/v1/team/users/" + bo.ID + "/password-link"
	denied(t, bo.c, "a link by somebody who is no admin", "POST", path, map[string]any{})
	var l struct{ URL string }
	c.ok(t, "POST", path, map[string]any{}, &l)
	_, token, ok := strings.Cut(l.URL, "/reset#token=")
	if !ok {
		t.Fatalf("the link is %q", l.URL)
	}
	var whose struct{ Email, MadeBy string }
	guest.ok(t, "POST", "/v1/password-links/inspect", map[string]string{"token": token}, &whose)
	if whose.Email != bo.Email || whose.MadeBy == "" {
		t.Errorf("the page behind the link says %+v", whose)
	}
	use := map[string]string{"token": token, "password": third}
	guest.ok(t, "POST", "/v1/password-links/use", use, nil)
	guest.fails(t, 404, "password_link_gone", "POST", "/v1/password-links/use", use)
	bo.c.fails(t, 401, "", "GET", "/v1/session", nil)
	if signIn(guest, second) == nil {
		t.Error("the old password still works")
	}
	if err := signIn(guest, third); err != nil {
		t.Errorf("the new password does not work: %v", err)
	}

	// Nobody makes one for the owner, who would then own this Kild.
	var me struct{ User struct{ ID string } }
	c.ok(t, "GET", "/v1/session", nil, &me)
	c.fails(t, 409, "self_change", "POST", "/v1/team/users/"+me.User.ID+"/password-link", map[string]any{})

	// Password managers find the page to change it.
	still := newClient(c.base)
	still.hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if code, h, _, err := still.raw("GET", "/.well-known/change-password", nil); err != nil || code != http.StatusFound || !strings.HasPrefix(h.Get("Location"), "/team?") {
		t.Errorf("/.well-known/change-password: %d %s %v", code, h.Get("Location"), err)
	}
}
