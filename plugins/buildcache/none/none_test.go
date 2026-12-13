package none_test

import (
	"context"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/buildcache/none"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "buildcache", Definition: component.Definition{ID: none.ID, Mode: component.ModeInProc, Factory: none.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
