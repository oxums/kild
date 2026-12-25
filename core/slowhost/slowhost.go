// Package slowhost gives a slow machine more time. The limits on how long a
// program may take to start and a new deployment to pass its first health check
// were chosen on servers; a small riscv64 board is several times slower, and
// would fail on them though nothing is wrong. runtime.slow_host_factor
// multiplies them (D378).
//
// A riscv64 server measures itself once, on its first start, and stores the
// factor as a setting anybody can change. Everywhere else it is 1.
package slowhost

import (
	"compress/flate"
	"io"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

const (
	key     = "runtime.slow_host_factor"
	lowest  = 1
	highest = 10
)

// SetFactor is how many times longer a start may take here.
var SetFactor = config.NewFloat(key, lowest,
	config.Desc("Slow server allowance", "Programs Kild starts and the first health check of a deployment get this many times their usual time limit. 1: the usual limits. "+
		"Raise it when starts time out on a small or old server that is only slow. A riscv64 server measures itself on its first start and sets it."),
	config.Range(lowest, highest), config.StepOf(0.5), config.GroupOf("runtime"))

var current atomic.Pointer[config.Resolver]

// Use makes r the settings Stretch reads where a caller has none of its own
// (components). Without it only KILD_RUNTIME_SLOW_HOST_FACTOR counts.
func Use(r *config.Resolver) { current.Store(r) }

// Stretch is d, times the factor. r may be nil (see Use).
func Stretch(r *config.Resolver, d time.Duration) time.Duration {
	if r == nil {
		if r = current.Load(); r == nil {
			r = config.NewResolver(nil, nil)
		}
	}
	return time.Duration(float64(d) * max(lowest, SetFactor.Get(r, config.Instance)))
}

// MeasureOnce sets the factor of a server of this arch that has none yet, by
// measuring for two seconds. Only riscv64 does: its boards are the slow ones,
// and no other server starts later for this. Whoever set a value keeps it.
func MeasureOnce(r *config.Resolver, arch string, log *slog.Logger) {
	if arch != "riscv64" || r.Resolve(key, config.Chain{{Scope: config.ScopeInstance}}).Source != config.FromDefault {
		return
	}
	f := Measure(2 * time.Second)
	if err := r.Set(config.Ref{Scope: config.ScopeInstance}, key, f, "system"); err != nil {
		log.Warn("the slow server allowance could not be stored, so it is measured again at the next start", "setting", key, "err", err)
		return
	}
	log.Info("measured this server: programs get this many times the usual time to start", "setting", key, "factor", f)
}

// usual is how many rounds of Measure's work a second one core of the servers
// the limits were made for does.
//
// shortcut: one number: a third of what one desktop does (about 250).
// Compare it with a real board as soon as somebody runs one.
const usual = 80

// Measure keeps one core busy for d and says which factor suits this machine:
// how many times slower than usual it is, rounded up to a half.
func Measure(d time.Duration) float64 {
	return factor(rounds(d))
}

// rounds compresses the same 64 KiB again and again: plain integer work and
// memory, which no processor has an instruction for, unlike a checksum. The
// fastest round counts: what else runs while a server starts only adds time.
//
// shortcut: it does not read from storage, where a board with an SD card waits
// most: runtime.slow_host_factor is there for whoever needs more.
func rounds(d time.Duration) float64 {
	block := make([]byte, 64<<10)
	x := uint32(1)
	for i := range block {
		x = x*1664525 + 1013904223
		block[i] = "kild builds and runs"[(x>>24)%20]
	}
	best := time.Duration(math.MaxInt64)
	w, _ := flate.NewWriter(io.Discard, flate.DefaultCompression) // the level is a valid one
	for start := time.Now(); time.Since(start) < d; {
		t := time.Now()
		w.Reset(io.Discard)
		_, _ = w.Write(block) // io.Discard takes everything
		_ = w.Close()
		best = min(best, max(time.Since(t), time.Microsecond))
	}
	return 1 / best.Seconds()
}

func factor(perSecond float64) float64 {
	if perSecond <= 0 {
		return highest
	}
	return min(highest, max(lowest, math.Ceil(usual/perSecond*2)/2))
}
