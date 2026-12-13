package victoria_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/telemetry/victoria"
	"github.com/lu2000luk/kild/test/conformance"
)

// TestConformance runs the telemetry suite against real Victoria stores. It
// downloads them, so it runs only when KILD_VICTORIA_CONFIG holds the instance
// config (ports and directories of the Linux test host), e.g.
//
//	KILD_VICTORIA_CONFIG='{"logsPort":20001,"metricsPort":20002,"tracesPort":20003,"dataDir":"/var/lib/kild-obs/v"}'
func TestConformance(t *testing.T) {
	raw := os.Getenv("KILD_VICTORIA_CONFIG")
	if raw == "" {
		t.Skip("set KILD_VICTORIA_CONFIG to run against real Victoria stores")
	}
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "telemetry",
		Definition: component.Definition{ID: victoria.ID, Mode: component.ModeInProc, Factory: victoria.New}, Config: json.RawMessage(raw)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
