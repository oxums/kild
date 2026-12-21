package probe

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/monitors/checks"
)

type instance struct {
	srv     *httptest.Server
	down    atomic.Bool
	revoked atomic.Bool
	mu      sync.Mutex
	results []Result
	hook    string
}

func newInstance(t *testing.T, hook string) *instance {
	in := &instance{hook: hook}
	in.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if in.down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/health" {
			return // the monitored site: no token
		}
		if r.Header.Get(TokenHeader) != "kpr_prb_1.secret" || in.revoked.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"title":"Probe token revoked","detail":"Create a new probe in Monitors › Probes."}`))
			return
		}
		switch r.URL.Path {
		case PathChecks:
			_ = json.NewEncoder(w).Encode(Plan{ProbeID: "prb_1", ProbeName: "eu-1", PollSeconds: 30, DownAfterSeconds: 300, Fallback: []string{in.hook},
				Checks: []Check{{MonitorID: "mon_1", Name: "web", IntervalSeconds: 60, Spec: checks.Spec{Type: checks.HTTP, URL: in.srvURL() + "/health"}}}})
		case PathResults:
			var rs Results
			_ = json.NewDecoder(r.Body).Decode(&rs)
			in.mu.Lock()
			in.results = append(in.results, rs.Results...)
			in.mu.Unlock()
		case "/health":
		}
	}))
	t.Cleanup(in.srv.Close)
	return in
}

func (in *instance) srvURL() string { return in.srv.URL }

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

// Edge case 14: past the grace period the probe posts the fallback itself,
// once per outage, and once more when the instance answers again.
func TestProbeFallback(t *testing.T) {
	var mu sync.Mutex
	var got []map[string]any
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		got = append(got, m)
		mu.Unlock()
	}))
	defer hook.Close()
	in := newInstance(t, hook.URL+"/T000/B000/secret")
	c := &clock{time.Now()}
	r := &Runner{Server: in.srv.URL, Token: "kpr_prb_1.secret", Dir: t.TempDir(), Now: c.now, Options: checks.Options{AllowLocal: true}}
	ctx := context.Background()
	if _, err := r.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if len(in.results) != 1 || !in.results[0].Up {
		t.Fatalf("results: %+v", in.results)
	}
	in.down.Store(true)
	for _, after := range []time.Duration{time.Minute, 4 * time.Minute, 6 * time.Minute, 7 * time.Minute, 30 * time.Minute} {
		c.t = c.t.Add(after)
		if _, err := r.Step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	if len(got) != 1 || got[0]["event"] != "kild.unreachable" || !strings.Contains(got[0]["text"].(string), "eu-1") || got[0]["content"] != got[0]["text"] {
		t.Fatalf("one fallback per outage: %+v", got)
	}
	mu.Unlock()
	// A restarted probe remembers it already told (the state file).
	r2 := &Runner{Server: in.srv.URL, Token: r.Token, Dir: r.Dir, Now: c.now, Options: r.Options}
	c.t = c.t.Add(time.Minute)
	if _, err := r2.Step(ctx); err != nil {
		t.Fatal(err)
	}
	in.down.Store(false)
	if _, err := r2.Step(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[1]["event"] != "kild.reachable" {
		t.Fatalf("recovery once: %+v", got)
	}
}

// Edge case 16: a revoked token stops the probe with the reason.
func TestProbeRevoked(t *testing.T) {
	in := newInstance(t, "https://hooks.example.test/x")
	in.revoked.Store(true)
	r := &Runner{Server: in.srv.URL, Token: "kpr_prb_1.secret", Dir: t.TempDir()}
	err := r.Run(context.Background())
	var rev *RevokedError
	if !errors.As(err, &rev) || !strings.Contains(err.Error(), "Probe token revoked") || !strings.Contains(err.Error(), "Create a new probe") {
		t.Fatalf("revoked: %v", err)
	}
}

// Edge case 17: the fallback targets on disk are readable by the owner only.
func TestProbeFilePerms(t *testing.T) {
	in := newInstance(t, "https://hooks.example.test/T/B/secret")
	dir := t.TempDir()
	r := &Runner{Server: in.srv.URL, Token: "kpr_prb_1.secret", Dir: dir, Options: checks.Options{AllowLocal: true}}
	if _, err := r.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(r.path())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(r.path())
	if !strings.Contains(string(b), "hooks.example.test/T/B/secret") {
		t.Fatalf("the fallback targets were not kept: %s", b)
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permission bits; the file sits in the user's profile")
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
}

func TestRedact(t *testing.T) {
	if redact("https://hooks.slack.com/services/T/B/x") != "https://hooks.slack.com/…" {
		t.Fatal(redact("https://hooks.slack.com/services/T/B/x"))
	}
}
