package fake_test

import (
	"context"
	"testing"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/plugins/storage/fake"
	"github.com/oxums/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "storage", Definition: component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
