package deno_test

import (
	"context"
	"os/exec"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/function/deno"
	"github.com/lu2000luk/kild/test/conformance"
)

// TestConformance runs the function suite on a real Deno when one is
// installed; without it the capability scenario still checks that f/deno
// says how to install it, and the rest skip with that reason.
func TestConformance(t *testing.T) {
	if testing.Short() {
		t.Skip("starts deno processes")
	}
	if _, err := exec.LookPath("deno"); err != nil {
		t.Log("deno is not installed: runtime scenarios skip (install: curl -fsSL https://deno.land/install.sh | sh)")
	}
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "function", Definition: component.Definition{ID: deno.ID, Mode: component.ModeInProc, Factory: deno.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
