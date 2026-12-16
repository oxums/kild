package fake_test

import (
	"context"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/function/fake"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "function", Definition: component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
