package upload_test

import (
	"context"
	"testing"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/plugins/source/upload"
	"github.com/oxums/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "source", Definition: component.Definition{ID: upload.ID, Mode: component.ModeInProc, Factory: upload.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
