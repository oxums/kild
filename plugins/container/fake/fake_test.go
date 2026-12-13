package fake_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/container/fake"
	"github.com/lu2000luk/kild/test/conformance"
)

// Fast simulated delays keep the suite quick.
var fast = json.RawMessage(`{"pullSeconds":0.05,"startSeconds":0.05,"stopSeconds":0.05,"healthSeconds":0.05,"tickMillis":20,"logLinesPerMinute":6000}`)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "container", Definition: component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New}, Config: fast})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
