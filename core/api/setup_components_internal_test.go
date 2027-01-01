package api

import (
	"errors"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/lu2000luk/kild/core/doctor"
)

// riscvHost is a riscv64 server for which Kild has these helper programs.
func riscvHost(helpers ...string) *doctor.Probe {
	return &doctor.Probe{FS: fstest.MapFS{}, GOOS: "linux", GOARCH: "riscv64", Helper: func(n string) bool { return slices.Contains(helpers, n) },
		LookPath: func(string) (string, error) { return "", errors.New("not found") }}
}

// TestSetupHidesMissing: on riscv64 setup recommends only what exists there. What does not says why, and
// the kind's next component that works takes its place.
func TestSetupHidesMissing(t *testing.T) {
	defs := []string{"b/railpack", "b/dockerfile", "c/container", "c/gvisor", "f/deno", "f/source", "o/victoria", "n/caddy"}
	host := riscvHost("caddy", "buildkit").Host("")
	host.CgroupV2 = true
	for _, p := range buildProposals(defs, nil, host, true, false, nil) {
		if !slices.Contains(defs, p.Component) {
			continue // a default of a kind this test leaves out
		}
		missing := slices.Contains([]string{"b/railpack", "c/gvisor", "f/deno", "o/victoria"}, p.Component)
		// o/victoria stays the default of its kind: nothing else keeps logs.
		if missing != !p.Available || missing && (p.Recommended || p.Default != (p.Component == "o/victoria") || len(p.Reason) < 20) {
			t.Errorf("%s: available %v, recommended %v, default %v, %q", p.Component, p.Available, p.Recommended, p.Default, p.Reason)
		}
		if (p.Component == "b/dockerfile" || p.Component == "f/source") && !p.Default {
			t.Errorf("%s does not take the place of what is missing: %+v", p.Component, p)
		}
	}
}
