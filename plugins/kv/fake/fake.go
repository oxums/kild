// Package fake is kv/fake: the built-in key-value engine on a throwaway directory,
// with switches that make it unreachable or slow, for dev mode, UI work, the
// parity harness and the conformance suite.
package fake

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/plugins/kv/builtin"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "kv/fake"

// Config is the instance config.
type Config struct {
	Unreachable bool `json:"unreachable"`
	LatencyMs   int  `json:"latencyMs"`
}

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake key-value",
  "properties": {
    "unreachable": {"type": "boolean", "default": false, "title": "Unreachable",
      "description": "Answer every call as if the store could not be reached, to watch the resource show the error and clients get 503.", "x-ui": {"group": "Simulation", "order": 1, "widget": "switch"}},
    "latencyMs": {"type": "integer", "default": 0, "minimum": 0, "maximum": 60000, "title": "Delay per call", "x-ui": {"group": "Simulation", "order": 2, "unit": "ms"}}
  }
}`)

func init() { sdk.Register(ID, New) }

// New is the kv/fake factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	var cur atomic.Pointer[Config]
	cur.Store(&Config{})
	gate := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			c := cur.Load()
			if c.LatencyMs > 0 {
				select {
				case <-time.After(time.Duration(c.LatencyMs) * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			if c.Unreachable {
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("the fake key-value store is set to unreachable: turn off Unreachable in its settings"))
			}
			return next(ctx, req)
		}
	})
	return builtin.Serve(env, builtin.Spec{ID: ID, Store: "fake", DisplayName: "Fake key-value", Schema: schema,
		Description:  "The built-in engine on a throwaway directory, with outage and latency switches. For dev mode, UI work and tests.",
		Interceptors: []connect.Interceptor{gate},
		Configure: func(raw json.RawMessage) error {
			c, err := sdk.Decode[Config](raw)
			if err != nil {
				return err
			}
			cur.Store(&c)
			return nil
		}})
}
