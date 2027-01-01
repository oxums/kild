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
