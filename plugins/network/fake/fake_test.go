package fake_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/plugins/network/fake"
	"github.com/oxums/kild/test/conformance"
)

var fast = json.RawMessage(`{"minIntervalMillis":10}`)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "network", Definition: component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New}, Config: fast})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
