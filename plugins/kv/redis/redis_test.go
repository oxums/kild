package redis_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/lu2000luk/kild/core/component"
	kvredis "github.com/lu2000luk/kild/plugins/kv/redis"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	mr := miniredis.RunT(t)
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "kv", Definition: component.Definition{ID: kvredis.ID, Mode: component.ModeInProc, Factory: kvredis.New},
		Config: json.RawMessage(`{"url":"redis://` + mr.Addr() + `/0","scanCount":20}`)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
