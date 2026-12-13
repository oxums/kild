package component

import (
	"testing"
	"time"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
)

func TestNegotiatePicksHighestShared(t *testing.T) {
	old := Supported["container"]
	Supported["container"] = []string{"1.0", "1.1", "1.3"}
	defer func() { Supported["container"] = old }()
	info := &componentv1.GetInfoResponse{Kind: "container", Contracts: []*componentv1.ContractVersion{
		{Name: "component", Versions: []string{"1.0"}},
		{Name: "container", Versions: []string{"1.10", "1.1", "1.3", "2.0"}},
	}}
	got, err := negotiate(info)
	if err != nil || got[1].Version != "1.3" {
		t.Fatalf("got %v, %v; want container 1.3", got, err)
	}
	info.Contracts[1].Versions = []string{"2.0"}
	if _, err := negotiate(info); !isPermanent(err) {
		t.Fatalf("no shared version must be permanent, got %v", err)
	}
	if !less("1.9", "1.10") {
		t.Error("versions must compare numerically")
	}
}

func TestBackoffBounds(t *testing.T) {
	for attempt := 0; attempt < 40; attempt++ {
		d := backoff(attempt, 100*time.Millisecond, 5*time.Second, 2, 0.2)
		want := min(100*time.Millisecond<<min(attempt, 30), 5*time.Second)
		if d > want || d < time.Duration(float64(want)*0.8)-time.Millisecond {
			t.Fatalf("attempt %d: %s outside [0.8·%s, %s]", attempt, d, want, want)
		}
	}
}

func TestParseLog(t *testing.T) {
	l := parseLog(`{"time":"2026-01-02T03:04:05Z","level":"WARN","msg":"slow","ms":42}`, "stderr")
	if l.Level != "warn" || l.Msg != "slow" || l.Attrs["ms"] != float64(42) || l.Time.Year() != 2026 {
		t.Errorf("parsed %+v", l)
	}
	if p := parseLog("plain text", "stdout"); p.Msg != "plain text" || p.Level != "info" {
		t.Errorf("plain %+v", p)
	}
}
