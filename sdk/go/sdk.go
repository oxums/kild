// Package sdk is the Go SDK for Kild components. It handles the handshake,
// the component.v1 service, health, typed config decoding and structured logs,
// so a component author writes only Configure and the kind's own service.
//
// A component is a Factory. The same Factory runs in two ways:
//
//	process mode:    func main() { sdk.Main(myFactory) }   // spawned by the host
//	in-process mode: sdk.Register("c/fake", myFactory)      // run inside kild, for fakes and dev mode
//
// Both speak the same ConnectRPC contract, so the host has one code path.
package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// ComponentContract is the component.v1 version this SDK speaks.
const ComponentContract = "1.0"

// Info is what GetInfo returns. The "component" contract is added for you.
type Info struct {
	ID          string // "c/fake"
	Kind        string // "container"
	Role        string // ingress only
	Version     string
	DisplayName string
	Description string
	Icon        string
	DocsURL     string
	Contracts   map[string][]string // kind contract → versions, e.g. {"container": {"1.0"}}
	// JSON Schema 2020-12 subset; see sdk/go/schema. Every field should carry a
	// default so the empty form is valid.
	InstanceSchema []byte
	BindingSchema  []byte
	ConfigVersion  uint32
	LiveReload     bool // Configure may be called while running
	Provides       []string
	// Stability is "stable" (or empty), "beta" or "experimental"; with where the component
	// comes from it gives its published support tier (D99).
	Stability string
	// Requirements are the programs it needs on its host, with complete install commands (D114).
	// Use the same values in the component's own errors: Requirement.Fix().
	Requirements []require.Requirement
}

// Plugin is a running component: its info, its hooks and its kind services.
// Only Info, Configure and Mount are required.
type Plugin struct {
	Info Info
	// Configure applies a validated config. Return an error to keep the old one.
	Configure func(ctx context.Context, config json.RawMessage) error
	// Mount registers the kind's ConnectRPC handlers, e.g.
	//   mux.Handle(containerv1connect.NewContainerServiceHandler(impl, opts...))
	Mount func(mux *http.ServeMux, opts ...connect.HandlerOption)

	// Validate adds checks the schema cannot express. Runs after schema validation passed.
	Validate func(ctx context.Context, config json.RawMessage, binding bool) *componentv1.Diagnostics
	// Test backs the "Test connection" button. Default: schema validation only.
	Test func(ctx context.Context, config json.RawMessage) *componentv1.TestConfigResponse
	// CheckOnConfigure runs Test after every Configure and fails the start when it does not pass, so a component
	// whose backend refuses its credentials shows an error instead of coming up healthy. Set it when Test only
	// checks the connection (no side effects that must wait, nothing that costs money).
	CheckOnConfigure bool
	// ResolveOptions fills x-options dropdowns.
	ResolveOptions func(ctx context.Context, req *componentv1.ResolveOptionsRequest) ([]*componentv1.Option, error)
	// Migrate upgrades a config from an older version to Info.ConfigVersion.
	Migrate func(ctx context.Context, from uint32, config json.RawMessage) (json.RawMessage, []string, error)
	// Reconcile is called after every start with the core's desired state.
	Reconcile func(ctx context.Context, desired json.RawMessage) ([]string, error)
	// Health is polled by the host's health checks once configured. nil = always healthy.
	Health func(ctx context.Context) error
	// Close runs on graceful shutdown, after the running calls ended or Grace is over. In process mode it has one
	// second more than Grace: then the process exits, even when the host's component.stop.timeout is longer.
	Close func()
	// Grace is how long a stop waits for running calls before it drops them (process mode). 0: DefaultGrace.
	// Keep it below the host's component.stop.timeout (5s by default). Raise it, not only that setting, when calls need longer to end.
	Grace time.Duration
}

// Env is what a Factory gets from its runtime.
type Env struct {
	InstanceID string
	StateDir   string // persistent per instance; empty when the host gave none
	Logger     *slog.Logger
	crash      func(reason string)
}

// Crash ends the component abruptly, as a real crash would: in process mode
// the process exits with code 3; in-process the server drops every connection.
// Used by fakes to demonstrate supervision.
func (e *Env) Crash(reason string) {
	e.Logger.Error("crashing on purpose", "reason", reason)
	if e.crash != nil {
		e.crash(reason)
	}
}

// Factory builds a Plugin. It is called again after every restart.
type Factory func(env *Env) (*Plugin, error)

// ---- built-in registry, for in-process components ----

var (
	regMu    sync.RWMutex
	registry = map[string]Factory{}
)

// Register makes a Factory available to the host in in-process mode under id.
// Call it from an init function.
func Register(id string, f Factory) {
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := registry[id]; dup {
		panic("sdk: duplicate built-in component " + id)
	}
	registry[id] = f
}

// Builtin returns a registered Factory.
func Builtin(id string) (Factory, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	f, ok := registry[id]
	return f, ok
}

// Builtins lists registered ids, sorted.
func Builtins() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(registry))
	for id := range registry {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// ---- typed config ----

// Decode turns a config into T. Unknown fields are ignored: the schema decides.
func Decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("decode config: %w", err)
	}
	return v, nil
}

// Config holds the current typed config, safe to read from any goroutine.
type Config[T any] struct{ p atomic.Pointer[T] }

// Set decodes raw and swaps it in.
func (c *Config[T]) Set(raw json.RawMessage) (*T, error) {
	v, err := Decode[T](raw)
	if err != nil {
		return nil, err
	}
	c.p.Store(&v)
	return &v, nil
}

// Get returns the current config, or the zero value before the first Configure.
func (c *Config[T]) Get() *T {
	if v := c.p.Load(); v != nil {
		return v
	}
	var zero T
	return &zero
}
