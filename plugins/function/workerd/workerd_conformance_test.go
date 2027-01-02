package workerd_test

import (
	"context"
	"os/exec"
	"testing"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/plugins/function/workerd"
	"github.com/oxums/kild/test/conformance"
)

// TestConformance runs the function suite on a real workerd when one is
// installed; without it the capability scenario checks that f/workerd says
// how to install it, and the runtime scenarios skip with that reason.
func TestConformance(t *testing.T) {
	if testing.Short() {
		t.Skip("starts workerd processes")
	}
	if _, err := exec.LookPath("workerd"); err != nil {
		t.Log("workerd is not installed: runtime scenarios skip (install: npm install -g workerd)")
	}
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "function", Definition: component.Definition{ID: workerd.ID, Mode: component.ModeInProc, Factory: workerd.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
