package static

import (
	"net/http"
	"testing"
)

func statsOf(t *testing.T, sv *Server) Stats {
	t.Helper()
	w := do(sv, "GET", "", StatsPath, TokenHdr, sv.Token)
	if w.Code != 200 {
		t.Fatalf("stats: %d %s", w.Code, w.Body.String())
	}
	st, err := ParseStats(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// Counting: live requests by class, previews apart (D310); unknown sites,
// sites with nothing live and unknown previews make no counter; the counts
// need the token.
func TestRequestCounts(t *testing.T) {
	sv, _ := site(t, map[string]string{"/index.html": "<h1>hi</h1>", "/about.html": "about"}, Site{CleanURLs: true}, FileSetOptions{})
	sv.Token = "secret-token-secret-token-secret-token"
	for range 3 {
		do(sv, "GET", "env1/web", "/") // 200
	}
	do(sv, "GET", "env1/web", "/about.html")                                                             // 301 (clean URLs)
	do(sv, "GET", "env1/web", "/missing")                                                                // 404
	do(sv, "POST", "env1/web", "/")                                                                      // 405
	do(sv, "GET", "env1/web", "/", "If-None-Match", do(sv, "GET", "env1/web", "/").Header().Get("ETag")) // 200 then 304
	do(sv, "GET", "env1/other", "/")                                                                     // nothing live: no counter
	if w := do(sv, "GET", "env1/web@d1", "/"); w.Code != 200 {                                           // a preview (from the history): counted apart
		t.Fatalf("preview: %d", w.Code)
	}
	do(sv, "GET", "env1/web@d1", "/missing") // a preview's 404
	do(sv, "GET", "env1/web@nope", "/")      // no such deployment: no counter
	do(sv, "GET", "env1/other@d1", "/")      // nor for an unknown site's preview

	if w := do(sv, "GET", "", StatsPath, TokenHdr, "wrong"); w.Code != http.StatusForbidden {
		t.Fatalf("stats with a wrong token: %d", w.Code)
	}
	got := statsOf(t, sv)
	if got.Boot == "" || got.Started.IsZero() || len(got.Sites) != 1 {
		t.Fatalf("stats %+v", got)
	}
	if c := got.Sites["env1/web"]; c != (Counts{8, 4, 2, 2, 0, 2, 1, 0, 1, 0}) {
		t.Fatalf("counts %v", c)
	}
}
