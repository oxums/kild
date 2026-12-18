package update

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAutoAllows(t *testing.T) {
	for _, c := range []struct {
		mode, cur, next string
		want            bool
	}{
		{"patch", "1.2.3", "1.2.4", true},
		{"patch", "1.2.3", "1.3.0", false},
		{"minor", "1.2.3", "1.3.0", true},
		{"minor", "1.2.3", "2.0.0", false},
		{"all", "1.2.3", "2.0.0", true},
		{"off", "1.2.3", "1.2.4", false},
		{"all", "1.2.3", "1.2.3", false}, // never the same version
		{"all", "1.2.3", "1.2.2", false}, // never a downgrade
		{"patch", "dev", "1.2.4", false}, // dev builds don't auto-update
	} {
		if got := AutoAllows(c.mode, c.cur, c.next); got != c.want {
			t.Errorf("AutoAllows(%q, %q, %q) = %v, want %v", c.mode, c.cur, c.next, got, c.want)
		}
	}
}

// Two stable releases at hour 0 and hour 10: the first is offered at hour 48, the second at hour 58.
func TestLatestAgedHoldsNewStableReleases(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases.json":
			_, _ = fmt.Fprintf(w, `{"releases":[{"version":"0.9.0","published":%q},{"version":"1.0.0","published":%q},{"version":"1.0.1","published":%q},{"version":"1.1.0-beta.1","published":%q}]}`,
				t0.Add(-30*24*time.Hour).Format(time.RFC3339), t0.Format(time.RFC3339), t0.Add(10*time.Hour).Format(time.RFC3339), t0.Add(11*time.Hour).Format(time.RFC3339))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := &Source{Base: srv.URL, Client: srv.Client()}
	ctx := context.Background()
	for _, c := range []struct {
		channel string
		at      time.Duration
		want    string
	}{
		{"stable", 20 * time.Hour, "0.9.0"},
		{"stable", 48 * time.Hour, "1.0.0"},
		{"stable", 58 * time.Hour, "1.0.1"},
		{"beta", 20 * time.Hour, "1.1.0-beta.1"}, // beta gets everything at once
	} {
		delay := 48 * time.Hour
		if c.channel != "stable" {
			delay = 0
		}
		r, err := s.LatestAged(ctx, c.channel, delay, t0.Add(c.at))
		if err != nil || r.Version != c.want {
			t.Errorf("%s at +%s: got %q, %v; want %q", c.channel, c.at, r.Version, err, c.want)
		}
	}
	// Only young releases: held, not an error to show.
	young := &Source{Base: srv.URL, Client: srv.Client()}
	if _, err := young.LatestAged(ctx, "stable", 60*24*time.Hour, t0.Add(time.Hour)); !IsCode(err, CodeHeld) {
		t.Errorf("all held: got %v, want CodeHeld", err)
	}
}

func TestPointerURLBustsCDNCache(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 30, 59, 0, time.UTC)
	if got, want := pointerURL(context.Background(), "x/stable.txt", now), fmt.Sprintf("x/stable.txt?date=%d", now.Truncate(time.Minute).Unix()); got != want {
		t.Errorf("manual: got %s, want %s", got, want)
	}
	if got, want := pointerURL(Scheduled(context.Background()), "x/stable.txt", now), "x/stable.txt?date=2026-12-18"; got != want {
		t.Errorf("scheduled: got %s, want %s", got, want)
	}
}
