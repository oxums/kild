package api_test

import "testing"

// TestConnectStartsHere: a link on another page, or in a mail, connects no provider to the account of whoever
// follows it. They land on their account page and press Connect there.
func TestConnectStartsHere(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	for from, want := range map[string]string{"cross-site": "/team", "same-site": "/team", "none": "/team", "same-origin": "/signin"} {
		res := owner.do("GET", "/v1/sso/sso_nobody/start?link=true", nil, nil, "Sec-Fetch-Site: "+from)
		if got := res.Request.URL; got.Path != want { // from here it goes on, and says that there is no such provider
			t.Errorf("%s: %s", from, got)
		}
	}
}
