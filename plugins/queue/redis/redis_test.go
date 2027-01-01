package redis_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/lu2000luk/kild/core/component"
	qredis "github.com/lu2000luk/kild/plugins/queue/redis"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	mr := miniredis.RunT(t)
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "queue", Definition: component.Definition{ID: qredis.ID, Mode: component.ModeInProc, Factory: qredis.New},
		Config: json.RawMessage(`{"url":"redis://` + mr.Addr() + `/0","pollMs":20}`)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
