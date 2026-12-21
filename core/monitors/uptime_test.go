package monitors

import (
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/monitors/checks"
)

// Edge case 15: the probe says down and the instance says up: both are
// shown, labelled by source, and probe.quorum decides; a silent probe is
// "not reporting", never down.
func TestProbeDisagrees(t *testing.T) {
	now := time.Now()
	m := &Monitor{ID: "mon_1", Name: "web"}
	own := checks.Result{Up: true, Value: 12, Message: "https://x answered 200 OK in 12ms."}
	probes := []ProbeResult{{ProbeName: "eu-1", Up: false, Message: "Connecting failed: timeout", At: now.Add(-time.Minute)}}
	r := combine(m, own, probes, 10*time.Minute, "any", now)
	if !r.Breach || !strings.Contains(r.Message, "Kild: https://x answered") || !strings.Contains(r.Message, "probe eu-1: Connecting failed") || !strings.Contains(r.Message, "1 of 2 sources") {
		t.Fatalf("any: %+v", r)
	}
	if r := combine(m, own, probes, 10*time.Minute, "all", now); r.Breach {
		t.Fatalf("all: one source down is not all: %+v", r)
	}
	if r := combine(m, own, probes, 10*time.Minute, "majority", now); r.Breach {
		t.Fatalf("majority of two needs both: %+v", r)
	}
	silent := []ProbeResult{{ProbeName: "eu-1", Up: false, At: now.Add(-time.Hour)}}
	r = combine(m, own, silent, 10*time.Minute, "any", now)
	if r.Breach || !strings.Contains(r.Message, "not reporting") {
		t.Fatalf("a silent probe must not count as down: %+v", r)
	}
	if r := combine(m, checks.Result{Up: false, Message: "x"}, nil, time.Minute, "all", now); !r.Breach {
		t.Fatalf("no probes: the instance decides: %+v", r)
	}
}

func TestFirstDueSpread(t *testing.T) {
	now := time.Now()
	iv := time.Minute
	seen := map[time.Time]bool{}
	for _, id := range []string{"mon_a", "mon_b", "mon_c", "mon_d"} {
		d := firstDue(id, now, iv, 30*time.Second)
		if d.After(now.Add(-iv+30*time.Second)) || d.Before(now.Add(-iv)) {
			t.Fatalf("%s: offset out of range: %v", id, now.Sub(d))
		}
		if firstDue(id, now, iv, 30*time.Second) != d {
			t.Fatal("the offset must be stable per monitor")
		}
		seen[d] = true
	}
	if len(seen) < 2 {
		t.Fatal("monitors were not spread")
	}
	if firstDue("x", now, iv, 0) != now.Add(-iv) {
		t.Fatal("no jitter: due at once")
	}
}

func TestUptimeCheckTypes(t *testing.T) {
	s, _, _ := newService(nil)
	for name, m := range map[string]*Monitor{
		"tcp no port": {Name: "x", Kind: "uptime", CheckType: "tcp", Host: "db.test"},
		"dns bad rec": {Name: "x", Kind: "uptime", CheckType: "dns", Host: "a.test", Record: "SRV"},
		"bad type":    {Name: "x", Kind: "uptime", CheckType: "icmp"},
	} {
		if err := s.Normalize(m); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	m := &Monitor{Name: "x", Kind: "uptime", CheckType: "cert", Host: "a.test", URL: "https://stale"}
	if err := s.Normalize(m); err != nil || m.Port != 443 || m.URL != "" {
		t.Fatalf("cert: %v %+v", err, m)
	}
	if sp := s.Spec(m); sp.ExpiresWithinDays != 14 || sp.Retries != 1 {
		t.Fatalf("defaults from settings: %+v", sp)
	}
	zero := 0
	m.Retries, m.ExpiresWithinDays = &zero, 30
	if sp := s.Spec(m); sp.ExpiresWithinDays != 30 || sp.Retries != 0 {
		t.Fatalf("the monitor's own: %+v", sp)
	}
}
