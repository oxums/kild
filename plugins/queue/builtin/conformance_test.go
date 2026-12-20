package builtin_test

import (
	"context"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/queue/builtin"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "queue", Definition: component.Definition{ID: builtin.ID, Mode: component.ModeInProc, Factory: builtin.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
