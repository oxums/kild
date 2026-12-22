package image_test

import (
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/volume/image"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(t.Context(), conformance.Options{Kind: "volume", Config: image.TestConfig(t.TempDir(), nil),
		Definition: component.Definition{ID: image.ID, Mode: component.ModeInProc, Factory: image.FakeFactory}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
