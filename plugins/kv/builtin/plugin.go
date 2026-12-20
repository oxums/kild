package builtin

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/gen/kild/kv/v1/kvv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// ID is the component id.
const ID = "kv/builtin"

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Built-in key-value",
  "properties": {}
}`)

func init() { sdk.Register(ID, New) }

// Spec describes a component that serves an Engine (kv/builtin and kv/fake).
type Spec struct {
	ID, Store, DisplayName, Description string
	Schema                              []byte
	// Configure applies a config (the fake's outages); nil: nothing to apply.
	Configure func(raw json.RawMessage) error
	// Interceptors run before every call (the fake's outages and latency).
	Interceptors []connect.Interceptor
}

// New is kv/builtin as a component: stores in projdb files under the
// instance's state directory. The core does not run it for its own kv
// resources: it runs an Engine over its data directory (D271).
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return Serve(env, Spec{ID: ID, Store: "builtin", DisplayName: "Built-in key-value", Schema: schema,
		Description: "Key-value stores kept by Kild itself in one SQLite file per store: versions and compare-and-set, expiry, ordered lists by prefix and watch. Nothing to install."})
}

// Serve builds the plugin for a Spec.
func Serve(env *sdk.Env, s Spec) (*sdk.Plugin, error) {
	dir, tmp := env.StateDir, ""
	if dir == "" {
		d, err := os.MkdirTemp("", "kild-kv-")
		if err != nil {
			return nil, err
		}
		dir, tmp = d, d
	}
	db := projdb.New(projdb.Options{Dir: filepath.Join(dir, "appdata"), Log: env.Logger})
	eng := NewEngine(db, nil, s.Store)
	ctx, stop := context.WithCancel(context.Background())
	go func() { // expired keys: hidden on read at once, deleted here
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				eng.SweepAll(ctx)
			}
		}
	}()
	return &sdk.Plugin{
		Info: sdk.Info{ID: s.ID, Kind: "kv", Version: "0.1.0", DisplayName: s.DisplayName, Icon: "key-round", Description: s.Description,
			Contracts: map[string][]string{"kv": {"1.0"}}, InstanceSchema: s.Schema, ConfigVersion: 1, LiveReload: true},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			if s.Configure == nil {
				return nil
			}
			return s.Configure(raw)
		},
		Mount: func(mux *http.ServeMux, o ...connect.HandlerOption) {
			if len(s.Interceptors) > 0 {
				o = append(o, connect.WithInterceptors(s.Interceptors...))
			}
			mux.Handle(kvv1connect.NewKVServiceHandler(eng, o...))
		},
		Close: func() {
			stop()
			_ = db.Close() // closing: nothing to report to
			if tmp != "" {
				_ = os.RemoveAll(tmp)
			}
		},
	}, nil
}
