package builtin

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/gen/kild/queue/v1/queuev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// ID is the component id.
const ID = "q/builtin"

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Built-in queues",
  "properties": {}
}`)

func init() { sdk.Register(ID, New) }

// Spec describes a component that serves an Engine (q/builtin and q/fake).
type Spec struct {
	ID, Store, DisplayName, Description string
	Schema                              []byte
	// Configure applies a config (the fake's outages); nil: nothing to apply.
	Configure func(raw json.RawMessage) error
	// Interceptors run before every call (the fake's outages and latency).
	Interceptors []connect.Interceptor
}

// New is q/builtin as a component: queues in projdb files under the
// instance's state directory. The core does not run it for its own queue
// resources: it runs an Engine over its data directory (D251).
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return Serve(env, Spec{ID: ID, Store: "builtin", DisplayName: "Built-in queues", Schema: schema,
		Description: "Queues kept by Kild itself in one SQLite file per queue: at-least-once delivery, retries, dead letters, ordering keys and deduplication. Nothing to install."})
}

// Serve builds the plugin for a Spec.
func Serve(env *sdk.Env, s Spec) (*sdk.Plugin, error) {
	dir, tmp := env.StateDir, ""
	if dir == "" {
		d, err := os.MkdirTemp("", "kild-queues-")
		if err != nil {
			return nil, err
		}
		dir, tmp = d, d
	}
	db := projdb.New(projdb.Options{Dir: filepath.Join(dir, "appdata"), Log: env.Logger})
	eng := NewEngine(db, nil, s.Store)
	return &sdk.Plugin{
		Info: sdk.Info{ID: s.ID, Kind: "queue", Version: "0.1.0", DisplayName: s.DisplayName, Icon: "inbox", Description: s.Description,
			Contracts: map[string][]string{"queue": {"1.0"}}, InstanceSchema: s.Schema, ConfigVersion: 1, LiveReload: true},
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
			mux.Handle(queuev1connect.NewQueueServiceHandler(eng, o...))
		},
		Close: func() {
			_ = db.Close() // closing: nothing to report to
			if tmp != "" {
				_ = os.RemoveAll(tmp)
			}
		},
	}, nil
}
