# Kild Go SDK

Write a Kild component in Go. The SDK handles the handshake, the shared
`kild.component.v1` service, gRPC health, typed config, structured logs and the
config-schema linter. You write `Configure` and your kind's service.

Contracts live in `proto/kild/<kind>/v1` and are **unstable** until Phase 1.

## A component in 40 lines

```go
package main

import (
	"context"
	"encoding/json"
	"net/http"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

type Config struct {
	Endpoint string `json:"endpoint"`
}

type backend struct {
	containerv1connect.UnimplementedContainerServiceHandler
	cfg sdk.Config[Config]
}

func New(env *sdk.Env) (*sdk.Plugin, error) {
	b := &backend{}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: "c/mine", Kind: "container", Version: "0.1.0", DisplayName: "My backend",
			Contracts:      map[string][]string{"container": {"1.0"}},
			InstanceSchema: []byte(`{"type":"object","properties":{"endpoint":{"type":"string","default":"unix:///run/x.sock"}}}`),
			ConfigVersion:  1,
			LiveReload:     true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error { _, err := b.cfg.Set(raw); return err },
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(containerv1connect.NewContainerServiceHandler(b, opts...))
		},
	}, nil
}

func main() { sdk.Main(New) }
```

Test it with the conformance kit, through the real process-mode handshake:

```
go build -o c-mine . && kild conformance ./c-mine
```

## How it runs

| Mode | How |
|---|---|
| Process | `sdk.Main(New)`. The host spawns the binary with `KILD_COMPONENT_*` env vars; the component listens on a unix socket (loopback TCP as fallback), prints `kild|1|unix|<path>` on stdout, and requires `Authorization: Bearer $KILD_COMPONENT_TOKEN` on every call. Closing stdin or SIGTERM asks for a graceful stop: running calls get `Plugin.Grace` (3 seconds), then `Close` runs. `sdk/BEHAVIOUR.md` is the exact list, for every SDK. |
| In-process | `sdk.Register("c/mine", New)` in an `init`. Used by Kild's own fakes in dev mode. Same contract, same code path in the host. |

Logs go through `env.Logger` (slog, JSON on stderr); the host shows them on the
component's card. `env.StateDir` is a persistent directory per instance:
container backends keep what they need there to reattach to running workloads
after a restart (`Recover`, `List`), which the conformance kit checks.

## Config schemas

JSON Schema 2020-12, restricted to what Kild's form renderer can show
(`schema.Lint` enforces it; `kild conformance` runs it). Give every field a
`default` so the empty form is valid. Hints:

| Hint | Effect |
|---|---|
| `x-ui: {widget, group, order, advanced, placeholder, help, unit}` | Layout |
| `x-secret: true` + `writeOnly: true` | Stored encrypted, never sent back to the browser; a form that leaves it out keeps the stored value, `null` clears it |
| `x-options: {rpc, dependsOn}` | Dropdown filled by `Plugin.ResolveOptions` |
| `x-action: "test"` | A "Test connection" button wired to `Plugin.Test` |
| `x-flow` | Multi-step setup (reserved) |

Not renderable, so rejected: `if/then/else`, `allOf`, `anyOf`, `not`,
`patternProperties`, maps (`additionalProperties` as a schema), type lists,
`oneOf` without a `const` discriminator or nested inside another `oneOf`, and
objects nested deeper than four levels.

## Helpers for fakes and demos

`sdk/go/sim`: `Smooth`/`Bursty` noise for metrics that drift like real ones, and
`Chaos` (`crashOnStart`, `crashAfterSeconds`, `unhealthy`) to watch the
supervisor react.
