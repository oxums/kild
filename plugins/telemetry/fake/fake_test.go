package fake_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/telemetry/fake"
	"github.com/lu2000luk/kild/test/conformance"
)

var fast = json.RawMessage(`{"tickMillis":20,"syntheticLogsPerMinute":600}`)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "telemetry", Definition: component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New}, Config: fast})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
