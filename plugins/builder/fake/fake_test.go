package fake_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/builder/fake"
	"github.com/lu2000luk/kild/test/conformance"
)

// Fast simulated delays keep the suite quick; cancel still needs a few ticks.
var fast = json.RawMessage(`{"stepSeconds":0.2,"linesPerStep":4}`)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "builder", Definition: component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New}, Config: fast})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
