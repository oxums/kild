package static

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"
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

// The hot path allocates nothing: the map lookup and the adds.
func TestCountingAllocatesNothing(t *testing.T) {
	var c counters
	c.init()
	key := "env1/web"
	c.site(key).add(200, false)
	if n := testing.AllocsPerRun(1000, func() { c.site(key).add(404, false) }); n != 0 {
		t.Fatalf("%v allocations per request", n)
	}
	header := "env1/web@dep_1"
	if n := testing.AllocsPerRun(1000, func() { c.site(header[:len("env1/web")]).add(200, true) }); n != 0 {
		t.Fatalf("%v allocations per preview request", n)
	}
}

func TestParseStats(t *testing.T) {
	var c counters
	c.init()
	c.site("e/a").add(503, false)
	c.site("e/b").add(204, false)
	c.site("e/b").add(502, true)
	var b bytes.Buffer
	if err := c.write(&b); err != nil {
		t.Fatal(err)
	}
	st, err := ParseStats(&b)
	if err != nil || st.Boot != c.boot || st.Sites["e/a"] != (Counts{1, 0, 0, 0, 1}) || st.Sites["e/b"] != (Counts{1, 1, 0, 0, 0, 1, 0, 0, 0, 1}) {
		t.Fatalf("%+v %v", st, err)
	}
	// an older kild static-serve writes five counts: no previews
	st, err = ParseStats(strings.NewReader("boot x 1\ne/a 3 2 1 0 0\n"))
	if err != nil || st.Sites["e/a"] != (Counts{3, 2, 1}) {
		t.Fatalf("old format: %+v %v", st, err)
	}
	for _, bad := range []string{"", "e/a 1 2 3 4 5\n", "boot x notanumber\n", "boot x 1\ne/a 1 2\n", "boot x 1\ne/a 1 2 3 4 -5\n", "boot x 1\ne/a 1 2 3 4 5 6 7\n", "boot x 1\ne/a 1 2 3 4 5 6 7 8 9 x\n"} {
		if _, err := ParseStats(strings.NewReader(bad)); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

// Rate math across reads, restarts, drops and deleted sites.
func TestCollector(t *testing.T) {
	var c Collector
	t0 := time.Unix(1000, 0)
	boot1 := Stats{Boot: "a", Started: t0.Add(-time.Hour), Sites: map[string]Counts{"e/s": {100, 90, 5, 5, 0}, "e/gone": {10, 10}}}
	c.Update(boot1, t0)
	if r := c.Sites()["e/s"]; r.PerSec != 0 || r.Totals[ClassAll] != 100 {
		t.Fatalf("first read: %+v", r)
	}
	c.Update(Stats{Boot: "a", Started: boot1.Started, Sites: map[string]Counts{"e/s": {120, 105, 5, 5, 5}, "e/gone": {10, 10}}}, t0.Add(2*time.Second))
	if r := c.Sites()["e/s"]; r.PerSec != 10 || r.Totals != (Counts{120, 105, 5, 5, 5}) {
		t.Fatalf("steady: %+v", r)
	}
	// preview requests add to their own totals, never to the live rate (D310)
	c.Update(Stats{Boot: "a", Started: boot1.Started, Sites: map[string]Counts{"e/s": {120, 105, 5, 5, 5, 50, 40, 0, 0, 10}, "e/gone": {10, 10}}}, t0.Add(3*time.Second))
	if r := c.Sites()["e/s"]; r.PerSec != 0 || r.Totals[Preview+ClassAll] != 50 || r.Totals[Preview+Class5xx] != 10 || r.Totals[ClassAll] != 120 {
		t.Fatalf("previews: %+v", r)
	}
	if r := c.Sites()["e/gone"]; r.PerSec != 0 {
		t.Fatalf("a quiet site: %+v", r)
	}
	// kild static-serve restarted 1 s before this read: 6 new requests over that second, added to the totals.
	c.Update(Stats{Boot: "b", Started: t0.Add(3 * time.Second), Sites: map[string]Counts{"e/s": {6, 6}}}, t0.Add(4*time.Second))
	r := c.Sites()["e/s"]
	if r.PerSec != 6 || r.Totals != (Counts{126, 111, 5, 5, 5, 50, 40, 0, 0, 10}) {
		t.Fatalf("after a restart: %+v", r)
	}
	if _, ok := c.Sites()["e/gone"]; ok {
		t.Fatal("a site missing after a restart kept its totals")
	}
	// A count lower than before within one boot counts as a fresh counter, never a negative rate.
	c.Update(Stats{Boot: "b", Started: t0.Add(3 * time.Second), Sites: map[string]Counts{"e/s": {2, 2}}}, t0.Add(6*time.Second))
	if r := c.Sites()["e/s"]; r.PerSec != 1 || r.Totals[ClassAll] != 128 {
		t.Fatalf("after a drop: %+v", r)
	}
	c.Fail()
	if r := c.Sites()["e/s"]; r.PerSec != 0 || r.Totals[ClassAll] != 128 {
		t.Fatalf("after a failed read: %+v", r)
	}
	// The same read twice in one instant: no division by zero.
	c.Update(Stats{Boot: "b", Started: t0, Sites: map[string]Counts{"e/s": {3, 3}}}, t0.Add(6*time.Second))
	if r := c.Sites()["e/s"]; r.PerSec != 0 {
		t.Fatalf("zero window: %+v", r)
	}
}
