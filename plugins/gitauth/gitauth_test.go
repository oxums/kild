package gitauth

import "testing"

func TestHeader(t *testing.T) {
	if k, v, ok := Header("https://git.example.com:8443/acme/web.git", "u", "p"); !ok || k != "http.https://git.example.com:8443/.extraHeader" || v != "Authorization: Basic dTpw" {
		t.Error(k, v, ok)
	}
	for _, u := range []string{"git@github.com:acme/web.git", "/srv/web.git", "::"} {
		if k, _, ok := Header(u, "u", "p"); ok {
			t.Errorf("%s: %s", u, k)
		}
	}
	if _, _, ok := Header("https://github.com/acme/web", "u", ""); ok {
		t.Error("no password")
	}
}
