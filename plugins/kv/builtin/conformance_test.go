package builtin_test

import (
	"context"
	"testing"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/plugins/kv/builtin"
	"github.com/oxums/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "kv", Definition: component.Definition{ID: builtin.ID, Mode: component.ModeInProc, Factory: builtin.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
