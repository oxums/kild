package api

import (
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/telemetry"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// Real wire traffic: workload pairs become resource pairs, rates feed the
// bubble, cumulative bytes become deltas and a counter reset counts from zero.
func TestCollectedTraffic(t *testing.T) {
	s := &Server{cfg: config.NewResolver(config.NewMemStore(), nil), traffic: newTrafficRecorder(nil),
		obs: &obs{deps: map[string]map[string]string{
			"depA": {telemetry.LabelResource: "resA"},
			"depB": {telemetry.LabelResource: "resB"},
		}, wires: map[string]map[[2]string]wireRate{}, wireLast: map[string][2]uint64{}}}
	t0 := time.Now()
	sample := func(t time.Time, ab, ba uint64) {
		// B is reported first, so the pair must be swapped into resource order.
		s.collectedTraffic("env", t, []*networkv1.WireSample{{A: "depB-0", B: "depA-1", AToBBps: 7, BToABps: 3, AToBBytes: ab, BToABytes: ba}})
	}
	pending := func() (ab, ba uint64) {
		w := s.traffic.pending[pairKey{"env", "resA", "resB"}]
		if w == nil {
			return 0, 0
		}
		return w.BytesAToB, w.BytesBToA
	}

	sample(t0, 100, 40)
	if ab, ba := pending(); ab != 40 || ba != 100 {
		t.Fatalf("first sample: got A→B %d, B→A %d, want 40, 100", ab, ba)
	}
	sample(t0.Add(time.Second), 150, 50)
	if ab, ba := pending(); ab != 50 || ba != 150 {
		t.Fatalf("delta: got A→B %d, B→A %d, want 50, 150", ab, ba)
	}
	sample(t0.Add(2*time.Second), 10, 60) // B→A counter reset to 10
	if ab, ba := pending(); ab != 60 || ba != 160 {
		t.Fatalf("reset: got A→B %d, B→A %d, want 60, 160", ab, ba)
	}

	if ab, ba, ok := s.wireSample("env", "resA", "resB", t0.Add(2*time.Second)); !ok || ab != 3 || ba != 7 {
		t.Fatalf("rates: got %d, %d, %v, want 3, 7, true", ab, ba, ok)
	}
	if ab, ba, ok := s.wireSample("env", "resB", "resA", t0.Add(2*time.Second)); !ok || ab != 7 || ba != 3 {
		t.Fatalf("reversed rates: got %d, %d, %v", ab, ba, ok)
	}
	if _, _, ok := s.wireSample("env", "resA", "resB", t0.Add(time.Hour)); ok {
		t.Fatal("stale rates should not be used")
	}
}
