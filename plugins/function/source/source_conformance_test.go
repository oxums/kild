package source_test

import (
	"context"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/function/source"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "function", Definition: component.Definition{ID: source.ID, Mode: component.ModeInProc, Factory: source.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
