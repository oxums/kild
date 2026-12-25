package cibuild

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
)

// A server takes the build for its own processor without a change of settings, whichever Kild has a release for.
func TestDefaultPlatforms(t *testing.T) {
	raw, err := bk.WithDefaults(Schema("", "", `"token": {"type": "string"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"amd64", "arm64", "riscv64"} {
		if !slices.Contains(c.Platforms, "linux/"+arch) {
			t.Errorf("%s is not in %v: a server of that kind builds for another one", arch, c.Platforms)
		}
	}
}

// Polling backs off while nothing changes and starts over when something does.
func TestPollBackoff(t *testing.T) {
	base, ceiling := 10*time.Second, 60*time.Second
	got := []time.Duration{}
	d := base
	for range 6 {
		d = nextInterval(d, base, ceiling, false)
		got = append(got, d)
	}
	want := []time.Duration{15 * time.Second, 22500 * time.Millisecond, 33750 * time.Millisecond, 50625 * time.Millisecond, 60 * time.Second, 60 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("intervals %v, want %v", got, want)
		}
	}
	if nextInterval(ceiling, base, ceiling, true) != base {
		t.Error("a change does not reset the interval")
	}
}

// 429: Retry-After in seconds or as a date, else GitLab's RateLimit-Reset, capped.
func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		h    http.Header
		want time.Duration
	}{
		{http.Header{"Retry-After": {"7"}}, 7 * time.Second},
		{http.Header{"Retry-After": {now.Add(20 * time.Second).Format(http.TimeFormat)}}, 20 * time.Second},
		{http.Header{"Ratelimit-Reset": {strconv.FormatInt(now.Add(90*time.Second).Unix(), 10)}}, 90 * time.Second},
		{http.Header{"Retry-After": {"86400"}}, 5 * time.Minute},
		{http.Header{"Retry-After": {"0"}}, time.Second},
		{http.Header{}, time.Minute},
	} {
		if got := retryAfter(c.h, now, 5*time.Minute); got != min(c.want, 5*time.Minute) {
			t.Errorf("%v: %v, want %v", c.h, got, c.want)
		}
	}
}

func TestCACert(t *testing.T) {
	if p, err := caPool(""); p != nil || err != nil {
		t.Errorf("empty: %v %v", p, err)
	}
	if _, err := caPool("not a certificate"); err == nil {
		t.Error("garbage accepted as caCert")
	}
}
