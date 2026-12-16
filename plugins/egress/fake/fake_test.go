package fake_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/egress/fake"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	for _, kind := range []string{"l3", "l7"} {
		t.Run(kind, func(t *testing.T) {
			results, err := conformance.Run(context.Background(), conformance.Options{
				Kind: "egress", Definition: component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New},
				Config: json.RawMessage(`{"kind":"` + kind + `"}`)})
			if err != nil {
				t.Fatal(err)
			}
			conformance.Report(t, results)
		})
	}
}
