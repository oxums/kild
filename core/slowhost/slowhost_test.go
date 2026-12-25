package slowhost

import (
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// unset takes away the factor that scripts/test-riscv64.sh gives emulated tests.
func unset(t *testing.T) {
	t.Setenv("KILD_RUNTIME_SLOW_HOST_FACTOR", "") // puts it back afterwards
	_ = os.Unsetenv("KILD_RUNTIME_SLOW_HOST_FACTOR")
}

func TestStretch(t *testing.T) {
	unset(t)
	if got := Stretch(config.NewResolver(nil, nil), 30*time.Second); got != 30*time.Second {
		t.Fatalf("without a setting: %s", got)
	}
	r := config.NewResolver(nil, map[string]any{"runtime.slow_host_factor": 2.5})
	if got := Stretch(r, 30*time.Second); got != 75*time.Second {
		t.Fatalf("times 2.5: %s", got)
	}
	Use(r)
	defer Use(nil)
	if got := Stretch(nil, time.Second); got != 2500*time.Millisecond {
		t.Fatalf("from Use: %s", got)
	}
}

func TestFactor(t *testing.T) {
	for per, want := range map[float64]float64{usual * 3: 1, usual: 1, usual / 1.2: 1.5, usual / 4: 4, 1: 10, 0: 10} {
		if got := factor(per); got != want {
			t.Errorf("%v rounds a second: factor %v, want %v", per, got, want)
		}
	}
	t.Logf("this machine: %.0f rounds a second, usual is %d", rounds(200*time.Millisecond), usual)
	if f := Measure(20 * time.Millisecond); f < 1 || f > 10 {
		t.Errorf("Measure: %v", f)
	}
}

// A riscv64 server is measured once; what somebody chose stays, and no other server is measured.
func TestMeasureOnce(t *testing.T) {
	unset(t)
	log, chain := slog.New(slog.DiscardHandler), config.Chain{{Scope: config.ScopeInstance}}
	r := config.NewResolver(config.NewMemStore(), nil)
	MeasureOnce(r, "amd64", log)
	if s := r.Resolve(key, chain).Source; s != config.FromDefault {
		t.Fatalf("amd64: %s", s)
	}
	MeasureOnce(r, "riscv64", log)
	if s := r.Resolve(key, chain).Source; s != config.FromOverride {
		t.Fatalf("riscv64: %s", s)
	}
	if err := r.Set(config.Ref{Scope: config.ScopeInstance}, key, 7.0, ""); err != nil {
		t.Fatal(err)
	}
	MeasureOnce(r, "riscv64", log)
	if f := SetFactor.Get(r, config.Instance); f != 7 {
		t.Fatalf("a chosen value became %v", f)
	}
}
