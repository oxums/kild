// Package component is Kild's component host: it runs components (process
// mode or in-process), negotiates contract versions, validates their config
// against their schema, supervises them through the lifecycle in
// docs/04-component-system.md, and reports every transition through OnEvent.
//
// Typical use (agent C wires this to the API and the live hub):
//
//	h := component.New(component.Options{Store: st, Config: resolver})
//	h.RegisterBuiltins()                       // in-process fakes registered with sdk.Register
//	h.OnEvent(func(e component.Event) { hub.Publish(e.Topic(), string(e.Kind), e.InstanceID, e.Payload()) })
//	h.Start(ctx)                               // loads and starts stored instances
//	info, _ := h.Describe(ctx, "c/fake")       // schema + defaults for the create form
//	snap, diag, err := h.Create(ctx, component.CreateRequest{Component: "c/fake", Name: "Fake", Config: cfg})
//	conn, _ := h.Conn(snap.ID)                 // containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
package component

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/slowhost"
	componentv1 "github.com/oxums/kild/gen/kild/component/v1"
	sdk "github.com/oxums/kild/sdk/go"
	"github.com/oxums/kild/sdk/go/require"
	"github.com/oxums/kild/sdk/go/schema"
)

// Options configure a Host.
type Options struct {
	Store  Store            // nil: an in-memory store
	Config *config.Resolver // nil: defaults and KILD_* env only
	Logger *slog.Logger     // nil: slog.Default()
	// StateDir overrides the component.state.dir setting.
	StateDir string
	// Desired returns the core's desired state for an instance, passed to
	// Reconcile after every start. nil: Reconcile gets an empty document.
	Desired func(ctx context.Context, instanceID string) (json.RawMessage, error)
	// Pins returns the packages of a component that were installed from an index (D362). nil: none.
	Pins func(ctx context.Context, componentID string) []PackagePin
	// Wasm runs components written as WebAssembly. nil: they are refused.
	Wasm *WasmRunner
}

// Host runs and supervises component instances. Safe for concurrent use.
type Host struct {
	opts  Options
	store Store
	cfg   *config.Resolver
	log   *slog.Logger

	mu        sync.RWMutex
	defs      map[string]Definition
	infos     map[string]*componentv1.GetInfoResponse
	instances map[string]*instance
	probes    map[string]*probe
	pkgs      packageSet // drop-in packages (packages.go)
	reqs      reqCache   // requirement checks (requirements.go)
	given     func(component string, cfg json.RawMessage) json.RawMessage

	subMu  sync.RWMutex
	subs   map[int]func(Event)
	nextID int

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// SetGiven sets what changes an instance's settings on their way to its plugin
// (an address that only means something to Kild). Call it before Start.
func (h *Host) SetGiven(f func(component string, cfg json.RawMessage) json.RawMessage) { h.given = f }

func (h *Host) give(component string, cfg json.RawMessage) json.RawMessage {
	if h.given == nil {
		return cfg
	}
	return h.given(component, cfg)
}

// New builds a Host. Call Register/RegisterBuiltins, then Start.
func New(opts Options) *Host {
	h := &Host{opts: opts, store: opts.Store, cfg: opts.Config, log: opts.Logger,
		defs: map[string]Definition{}, infos: map[string]*componentv1.GetInfoResponse{},
		instances: map[string]*instance{}, probes: map[string]*probe{}, subs: map[int]func(Event){}}
	if h.store == nil {
		h.store = NewMemStore()
	}
	if h.cfg == nil {
		h.cfg = config.NewResolver(nil, nil)
	}
	if h.log == nil {
		h.log = slog.Default()
	}
	h.log = h.log.With("area", "component")
	h.ctx, h.cancel = context.WithCancel(context.Background())
	return h
}

// ---- definitions ----

// Register adds or replaces how to run a component. Replacing one drops its cached info.
func (h *Host) Register(def Definition) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.defs[def.ID] = def
	delete(h.infos, def.ID)
}

// RegisterBuiltins registers every sdk.Register'ed factory in in-process mode.
func (h *Host) RegisterBuiltins() {
	for _, id := range sdk.Builtins() {
		f, _ := sdk.Builtin(id)
		h.Register(Definition{ID: id, Mode: ModeInProc, Factory: f})
	}
}

// Definitions lists registered components, sorted by id.
func (h *Host) Definitions() []Definition {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]Definition, 0, len(h.defs))
	for _, d := range h.defs {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (h *Host) definition(id string) (Definition, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	d, ok := h.defs[id]
	if !ok {
		return Definition{}, fmt.Errorf("component %q: %w", id, ErrNotFound)
	}
	return d, nil
}

// ---- lifecycle of the host ----

// Start loads every stored instance in one query and starts its supervisor.
func (h *Host) Start(ctx context.Context) error {
	recs, err := h.store.ListInstances(ctx)
	if err != nil {
		return fmt.Errorf("load component instances: %w", err)
	}
	for _, r := range recs {
		def, err := h.definition(r.Component)
		if err != nil {
			h.log.Error("instance of an unknown component; leaving it stopped", "instance", r.ID, "component", r.Component)
			def = Definition{ID: r.Component, Mode: ModeProcess} // supervised into Degraded with a clear reason
		}
		h.spawn(newInstance(h, def, r))
	}
	return nil
}

func (h *Host) spawn(in *instance) {
	h.mu.Lock()
	h.instances[in.id] = in
	h.mu.Unlock()
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		in.run(h.ctx)
	}()
}

// Close drains and stops every instance and probe, waiting until ctx ends.
func (h *Host) Close(ctx context.Context) error {
	h.cancel()
	h.mu.Lock()
	for _, p := range h.probes {
		p.close()
	}
	h.mu.Unlock()
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ---- events ----

// OnEvent registers f for every host event: state changes, log lines,
// created/updated/deleted. f runs synchronously on the emitting goroutine, so
// it must not block (hand off to a channel or the live hub's queue).
// The returned func unsubscribes.
func (h *Host) OnEvent(f func(Event)) (cancel func()) {
	h.subMu.Lock()
	id := h.nextID
	h.nextID++
	h.subs[id] = f
	h.subMu.Unlock()
	return func() {
		h.subMu.Lock()
		delete(h.subs, id)
		h.subMu.Unlock()
	}
}

func (h *Host) emit(e Event) {
	h.subMu.RLock()
	subs := make([]func(Event), 0, len(h.subs))
	for _, f := range h.subs {
		subs = append(subs, f)
	}
	h.subMu.RUnlock()
	for _, f := range subs {
		f(e)
	}
}

// ---- component info ----

// ComponentInfo is what the create form needs: identity, both schemas, the
// initial values and any lint findings.
type ComponentInfo struct {
	ID             string              `json:"id"`
	Kind           string              `json:"kind"`
	Role           string              `json:"role,omitempty"`
	Version        string              `json:"version"`
	DisplayName    string              `json:"displayName"`
	Description    string              `json:"description,omitempty"`
	Icon           string              `json:"icon,omitempty"`
	DocsURL        string              `json:"docsUrl,omitempty"`
	Mode           Mode                `json:"mode"`
	Contracts      map[string][]string `json:"contracts"`
	InstanceSchema json.RawMessage     `json:"instanceSchema"`
	BindingSchema  json.RawMessage     `json:"bindingSchema,omitempty"`
	Defaults       json.RawMessage     `json:"defaults"` // initial form values
	SecretPaths    []string            `json:"secretPaths,omitempty"`
	ConfigVersion  uint32              `json:"configVersion"`
	LiveReload     bool                `json:"liveReload"`
	Provides       []string            `json:"provides,omitempty"`
	SchemaIssues   []schema.Issue      `json:"schemaIssues,omitempty"` // non-empty: the form may not render everything
	Stability      string              `json:"stability,omitempty"`    // stable (or empty), beta, experimental
	Tier           Tier                `json:"tier"`                   // published support tier (D99)
	Package        *PackageRef         `json:"package,omitempty"`      // the drop-in package it came from
	Sandbox        *WasmSandbox        `json:"sandbox,omitempty"`      // mode wasm: what holds it
	// Requirements are the programs it declares it needs (D114); the API shows them checked, as require.RequirementStatus.
	Requirements []require.Requirement `json:"-"`
}

// Describe returns a component's info, asking it once (through a probe when no
// instance runs) and caching the answer.
func (h *Host) Describe(ctx context.Context, componentID string) (*ComponentInfo, error) {
	def, err := h.definition(componentID)
	if err != nil {
		return nil, err
	}
	info := h.cachedInfo(componentID)
	if info == nil {
		err := h.withProbe(ctx, def, func(p *proc) error {
			cctx, cancel := context.WithTimeout(ctx, setCallTimeout.Get(h.cfg, config.Instance))
			defer cancel()
			res, err := componentClient(p).GetInfo(cctx, connect.NewRequest(&componentv1.GetInfoRequest{HostContracts: hostContracts()}))
			if err != nil {
				return err
			}
			info = res.Msg
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("describe %s: %w", componentID, err)
		}
		h.storeInfo(def, info)
	}
	return h.toInfo(def, info), nil
}

func (h *Host) toInfo(def Definition, info *componentv1.GetInfoResponse) *ComponentInfo {
	out := &ComponentInfo{ID: info.Id, Kind: info.Kind, Role: info.Role, Version: info.Version, DisplayName: info.DisplayName,
		Description: info.Description, Icon: info.Icon, DocsURL: info.DocsUrl, Mode: def.Mode, Contracts: map[string][]string{},
		InstanceSchema: orObject(info.InstanceSchema), BindingSchema: info.BindingSchema, ConfigVersion: info.ConfigVersion,
		LiveReload: info.ConfigReload == componentv1.ConfigReload_CONFIG_RELOAD_LIVE, Provides: info.Provides, Defaults: json.RawMessage("{}")}
	for _, c := range info.Contracts {
		out.Contracts[c.Name] = c.Versions
	}
	out.Stability, out.Tier, out.Package = info.Stability, tierOf(def, info.Stability), def.Package
	out.Sandbox = h.sandbox(def.Mode, def.Permissions)
	out.Requirements = append(slices.Clone(def.Requirements), require.FromProto(info.Requirements)...)
	lim := schema.Limits{MaxDepth: setSchemaDepth.Get(h.cfg, config.Instance)}
	out.SchemaIssues = schema.Lint(out.InstanceSchema, lim)
	if len(info.BindingSchema) > 0 {
		for _, is := range schema.Lint(info.BindingSchema, lim) {
			is.Path = "binding:" + is.Path
			out.SchemaIssues = append(out.SchemaIssues, is)
		}
	}
	if s, err := schema.Compile(out.InstanceSchema); err == nil {
		out.Defaults, _ = json.Marshal(s.Defaults())
		out.SecretPaths = s.SecretPaths()
	}
	return out
}

func orObject(b []byte) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage(`{"type":"object"}`)
	}
	return b
}

// CatalogEntry is one registered component with its info, or why it could not be described.
type CatalogEntry struct {
	Definition Definition     `json:"definition"`
	Info       *ComponentInfo `json:"info,omitempty"`
	Error      string         `json:"error,omitempty"`
	// Requirements is what it needs from the host it would run on, checked there (D114); the API fills it.
	Requirements *require.RequirementReport `json:"requirements,omitempty"`
	// Unavailable is set where this server's processor has no build of it (D378); the API fills it.
	Unavailable string `json:"unavailable,omitempty" doc:"Why it cannot run on this server, and what to use instead. Adding it answers 422 not_on_this_machine."`
}

// Catalog describes every registered component, in parallel.
func (h *Host) Catalog(ctx context.Context) []CatalogEntry {
	defs := h.Definitions()
	out := make([]CatalogEntry, len(defs))
	var wg sync.WaitGroup
	for i, d := range defs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i].Definition = d
			info, err := h.Describe(ctx, d.ID)
			if err != nil {
				out[i].Error = err.Error()
			}
			out[i].Info = info
		}()
	}
	wg.Wait()
	return out
}

func (h *Host) cachedInfo(componentID string) *componentv1.GetInfoResponse {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.infos[componentID]
}

func (h *Host) storeInfo(def Definition, info *componentv1.GetInfoResponse) {
	h.mu.Lock()
	h.infos[def.ID] = info
	h.mu.Unlock()
}

// ---- validation ----

// InvalidConfigError carries per-field errors; the API returns them as 422.
type InvalidConfigError struct{ Diagnostics *componentv1.Diagnostics }

func (e *InvalidConfigError) Error() string {
	parts := make([]string, 0, len(e.Diagnostics.Errors))
	for _, fe := range e.Diagnostics.Errors {
		parts = append(parts, strings.TrimSpace(fe.Path+" "+fe.Message))
	}
	return "invalid config: " + strings.Join(parts, "; ")
}

// Validate checks a config: the schema first (locally, no round trip), then
// the component's own ValidateConfig. With instanceID set, secrets left out
// of cfg are taken from the stored config, as Update would.
func (h *Host) Validate(ctx context.Context, componentID, instanceID string, cfg json.RawMessage, binding bool) (*componentv1.Diagnostics, error) {
	info, err := h.Describe(ctx, componentID)
	if err != nil {
		return nil, err
	}
	raw := info.InstanceSchema
	if binding {
		raw = orObject(info.BindingSchema)
	}
	sch, err := schema.Compile(raw)
	if err != nil {
		return nil, fmt.Errorf("component schema: %w", err)
	}
	if instanceID != "" && !binding {
		if in, err := h.instance(instanceID); err == nil {
			if cfg, err = sch.MergeSecrets(in.record().Config, cfg); err != nil {
				return nil, err
			}
		}
	}
	if errs := sch.Validate(cfg); len(errs) > 0 {
		return &componentv1.Diagnostics{Errors: errs}, nil
	}
	var d *componentv1.Diagnostics
	err = h.call(ctx, componentID, instanceID, func(cctx context.Context, p *proc) error {
		res, err := componentClient(p).ValidateConfig(cctx, connect.NewRequest(&componentv1.ValidateConfigRequest{Config: cfg, ConfigVersion: info.ConfigVersion, Binding: binding}))
		if err != nil {
			return err
		}
		d = res.Msg.Diagnostics
		return nil
	})
	if d == nil {
		d = &componentv1.Diagnostics{}
	}
	return d, err
}

// TestConfig runs the component's "Test connection" for an unsaved config.
func (h *Host) TestConfig(ctx context.Context, componentID, instanceID string, cfg json.RawMessage) (*componentv1.TestConfigResponse, error) {
	cfg, err := h.withStoredSecrets(ctx, componentID, instanceID, cfg)
	if err != nil {
		return nil, err
	}
	var out *componentv1.TestConfigResponse
	err = h.call(ctx, componentID, instanceID, func(cctx context.Context, p *proc) error {
		res, err := componentClient(p).TestConfig(cctx, connect.NewRequest(&componentv1.TestConfigRequest{Config: h.give(componentID, cfg)}))
		if err == nil {
			out = res.Msg
		}
		return err
	})
	return out, err
}

// ResolveOptions fills an x-options dropdown from the form's current values.
func (h *Host) ResolveOptions(ctx context.Context, componentID, instanceID string, req *componentv1.ResolveOptionsRequest) ([]*componentv1.Option, error) {
	cfg, err := h.withStoredSecrets(ctx, componentID, instanceID, req.Config)
	if err != nil {
		return nil, err
	}
	req.Config = h.give(componentID, cfg)
	var out []*componentv1.Option
	err = h.call(ctx, componentID, instanceID, func(cctx context.Context, p *proc) error {
		res, err := componentClient(p).ResolveOptions(cctx, connect.NewRequest(req))
		if err == nil {
			out = res.Msg.Options
		}
		return err
	})
	return out, err
}

func (h *Host) withStoredSecrets(ctx context.Context, componentID, instanceID string, cfg json.RawMessage) (json.RawMessage, error) {
	if instanceID == "" {
		return cfg, nil
	}
	info, err := h.Describe(ctx, componentID)
	if err != nil {
		return nil, err
	}
	in, err := h.instance(instanceID)
	if err != nil {
		return nil, err
	}
	sch, err := schema.Compile(info.InstanceSchema)
	if err != nil {
		return nil, err
	}
	return sch.MergeSecrets(in.record().Config, cfg)
}

// call runs f against the instance's process when it is serving, otherwise
// against a probe of the component.
func (h *Host) call(ctx context.Context, componentID, instanceID string, f func(context.Context, *proc) error) error {
	timeout := setCallTimeout.Get(h.cfg, config.Instance)
	if instanceID != "" {
		if in, err := h.instance(instanceID); err == nil {
			if p, _ := in.serving(); p != nil {
				cctx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				return f(cctx, p)
			}
		}
	}
	def, err := h.definition(componentID)
	if err != nil {
		return err
	}
	return h.withProbe(ctx, def, func(p *proc) error {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return f(cctx, p)
	})
}

// ---- instances ----

// CreateRequest creates an instance.
type CreateRequest struct {
	ID        string          `json:"id,omitempty"` // empty: generated
	Component string          `json:"component"`
	Name      string          `json:"name"`
	Config    json.RawMessage `json:"config"`
	Disabled  bool            `json:"disabled,omitempty"` // create without starting
}

// Create validates the config, stores the instance and starts it. An invalid
// config returns *InvalidConfigError with the diagnostics.
func (h *Host) Create(ctx context.Context, req CreateRequest) (Snapshot, error) {
	def, err := h.definition(req.Component)
	if err != nil {
		return Snapshot{}, err
	}
	info, err := h.Describe(ctx, req.Component)
	if err != nil {
		return Snapshot{}, err
	}
	if len(req.Config) == 0 {
		req.Config = info.Defaults
	} else if merged, err := withDefaults(info.Defaults, req.Config); err == nil {
		req.Config = merged
	}
	d, err := h.Validate(ctx, req.Component, "", req.Config, false)
	if err != nil {
		return Snapshot{}, err
	}
	if len(d.Errors) > 0 {
		return Snapshot{}, &InvalidConfigError{Diagnostics: d}
	}
	if req.ID == "" {
		req.ID = newID()
	}
	if req.Name == "" {
		req.Name = info.DisplayName
	}
	h.mu.RLock()
	_, dup := h.instances[req.ID]
	h.mu.RUnlock()
	if dup {
		return Snapshot{}, fmt.Errorf("instance %q already exists", req.ID)
	}
	now := time.Now().UTC()
	rec := Record{ID: req.ID, Component: req.Component, Name: req.Name, Config: req.Config, ConfigVersion: info.ConfigVersion,
		Enabled: !req.Disabled, CreatedAt: now, UpdatedAt: now}
	if err := h.put(ctx, rec); err != nil {
		return Snapshot{}, err
	}
	in := newInstance(h, def, rec)
	snap := in.snapshot()
	h.emit(Event{Kind: EventCreated, InstanceID: rec.ID, Time: now, Snapshot: &snap})
	h.spawn(in)
	return snap, nil
}

// UpdateRequest changes an instance. Nil fields are left alone. Secrets left
// out of Config keep their stored value; an explicit null clears one.
type UpdateRequest struct {
	Name   *string         `json:"name,omitempty"`
	Config json.RawMessage `json:"config,omitempty"`
}

// Update validates and applies a change. A running instance is reconfigured
// live (Reconfiguring) or restarted, depending on the component; if the
// component rejects the new config, the old one stays and is kept in the store.
func (h *Host) Update(ctx context.Context, id string, req UpdateRequest) (Snapshot, error) {
	in, err := h.instance(id)
	if err != nil {
		return Snapshot{}, err
	}
	rec := in.record()
	if req.Name != nil {
		rec.Name = *req.Name
	}
	if len(req.Config) > 0 {
		info, err := h.Describe(ctx, rec.Component)
		if err != nil {
			return Snapshot{}, err
		}
		sch, err := schema.Compile(info.InstanceSchema)
		if err != nil {
			return Snapshot{}, err
		}
		merged, err := sch.MergeSecrets(rec.Config, req.Config)
		if err != nil {
			return Snapshot{}, err
		}
		// As Create: fields the new config leaves out take the schema defaults (a PUT of
		// two ports left o/victoria without a version to download).
		if full, err := withDefaults(info.Defaults, merged); err == nil {
			merged = full
		}
		d, err := h.Validate(ctx, rec.Component, id, merged, false)
		if err != nil {
			return Snapshot{}, err
		}
		if len(d.Errors) > 0 {
			return Snapshot{}, &InvalidConfigError{Diagnostics: d}
		}
		rec.Config, rec.ConfigVersion = merged, info.ConfigVersion
	}
	rec.UpdatedAt = time.Now().UTC()
	if len(req.Config) > 0 {
		if err := in.send(ctx, command{op: opReconfigure, rec: rec}); err != nil {
			return in.snapshot(), err
		}
	}
	in.mu.Lock()
	in.rec.Name, in.snap.Name, in.rec.UpdatedAt = rec.Name, rec.Name, rec.UpdatedAt
	saved := in.rec
	in.mu.Unlock()
	if err := h.put(ctx, saved); err != nil {
		return in.snapshot(), err
	}
	snap := in.snapshot()
	h.emit(Event{Kind: EventUpdated, InstanceID: id, Time: time.Now(), Snapshot: &snap})
	return snap, nil
}

// Delete drains and stops an instance and removes it. Destructive: the API
// must ask for confirmation first.
func (h *Host) Delete(ctx context.Context, id string) error {
	in, err := h.instance(id)
	if err != nil {
		return err
	}
	if err := in.send(ctx, command{op: opDelete}); err != nil && !errors.Is(err, errDeleted) {
		return err
	}
	<-in.done
	if err := h.store.DeleteInstance(ctx, id); err != nil {
		return err
	}
	h.mu.Lock()
	delete(h.instances, id)
	h.mu.Unlock()
	if dir, err := h.stateDir(id); err == nil {
		_ = os.RemoveAll(dir)
	}
	h.emit(Event{Kind: EventDeleted, InstanceID: id, Time: time.Now()})
	return nil
}

// StartInstance enables and starts an instance (or retries a Degraded one now).
func (h *Host) StartInstance(ctx context.Context, id string) error {
	return h.persistAfter(ctx, id, command{op: opStart})
}

// Stop drains and stops an instance and keeps it stopped across host restarts.
func (h *Host) Stop(ctx context.Context, id string) error {
	return h.persistAfter(ctx, id, command{op: opStop})
}

// Restart drains, stops and starts an instance, resetting its backoff.
func (h *Host) Restart(ctx context.Context, id string) error {
	return h.persistAfter(ctx, id, command{op: opRestart})
}

// Kill ends the instance's process abruptly, as a crash would; the supervisor
// then restarts it with backoff. Dangerous: the API must ask for confirmation.
func (h *Host) Kill(ctx context.Context, id string) error {
	in, err := h.instance(id)
	if err != nil {
		return err
	}
	return in.send(ctx, command{op: opKill})
}

// put saves rec, telling the store which pointers are secrets so it can
// encrypt them. It uses the cached info only (no probe): when the schema is
// not known yet the store keeps already-encrypted values encrypted.
func (h *Host) put(ctx context.Context, rec Record) error {
	if info := h.cachedInfo(rec.Component); info != nil {
		if s, err := schema.Compile(orObject(info.InstanceSchema)); err == nil {
			rec.SecretPaths = s.SecretPaths()
		}
	}
	return h.store.PutInstance(ctx, rec)
}

func (h *Host) persistAfter(ctx context.Context, id string, c command) error {
	in, err := h.instance(id)
	if err != nil {
		return err
	}
	before := in.record().Enabled
	if err := in.send(ctx, c); err != nil {
		return err
	}
	if rec := in.record(); rec.Enabled != before {
		rec.UpdatedAt = time.Now().UTC()
		return h.put(ctx, rec)
	}
	return nil
}

// Get returns one instance's snapshot.
func (h *Host) Get(id string) (Snapshot, error) {
	in, err := h.instance(id)
	if err != nil {
		return Snapshot{}, err
	}
	return in.snapshot(), nil
}

// List returns every instance, oldest first.
func (h *Host) List() []Snapshot {
	h.mu.RLock()
	ins := make([]*instance, 0, len(h.instances))
	for _, in := range h.instances {
		ins = append(ins, in)
	}
	h.mu.RUnlock()
	sort.Slice(ins, func(i, j int) bool { return ins[i].record().CreatedAt.Before(ins[j].record().CreatedAt) })
	out := make([]Snapshot, len(ins))
	for i, in := range ins {
		out[i] = in.snapshot()
	}
	return out
}

// RedactedConfig is an instance's config safe for a browser: secrets removed,
// with the pointers of those that are set.
type RedactedConfig struct {
	Config        json.RawMessage `json:"config"`
	ConfigVersion uint32          `json:"configVersion"`
	SecretsSet    []string        `json:"secretsSet,omitempty"`
}

// Config returns an instance's config with secrets redacted.
func (h *Host) Config(ctx context.Context, id string) (RedactedConfig, error) {
	in, err := h.instance(id)
	if err != nil {
		return RedactedConfig{}, err
	}
	rec := in.record()
	info, err := h.Describe(ctx, rec.Component)
	if err != nil {
		return RedactedConfig{}, err
	}
	sch, err := schema.Compile(info.InstanceSchema)
	if err != nil {
		return RedactedConfig{}, err
	}
	cfg, set, err := sch.Redact(rec.Config)
	return RedactedConfig{Config: cfg, ConfigVersion: rec.ConfigVersion, SecretsSet: set}, err
}

// Logs returns the instance's recent log lines, oldest first.
func (h *Host) Logs(id string) ([]LogLine, error) {
	in, err := h.instance(id)
	if err != nil {
		return nil, err
	}
	return in.recentLogs(), nil
}

// Conn reaches an instance's kind services:
//
//	c, _ := h.Conn(id)
//	cl := containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL)
//
// The client follows restarts: build it once and keep it. Calls made while the
// instance is not serving fail with connect.CodeUnavailable; streams end when
// the process does.
type Conn struct {
	HTTPClient connect.HTTPClient
	BaseURL    string
}

// Conn returns a stable connection to an instance.
func (h *Host) Conn(id string) (Conn, error) {
	in, err := h.instance(id)
	if err != nil {
		return Conn{}, err
	}
	return Conn{HTTPClient: routingClient{in}, BaseURL: "http://component"}, nil
}

type routingClient struct{ in *instance }

func (r routingClient) Do(req *http.Request) (*http.Response, error) {
	p, state := r.in.serving()
	if p == nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("component instance %s takes no calls right now, its state is %s", r.in.id, state))
	}
	return p.client.Do(req)
}

func (h *Host) instance(id string) (*instance, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	in, ok := h.instances[id]
	if !ok {
		return nil, fmt.Errorf("component instance %q: %w", id, ErrNotFound)
	}
	return in, nil
}

// ---- process plumbing ----

func (h *Host) startSpec(def Definition, instanceID string, sink func(LogLine)) (startSpec, error) {
	dir, err := h.stateDir(instanceID)
	if err != nil {
		return startSpec{}, err
	}
	sockDir := setSocketDir.Get(h.cfg, config.Instance)
	if sockDir == "" {
		sockDir = os.TempDir()
	}
	s := startSpec{
		def: def, instanceID: instanceID, stateDir: dir, token: randHex(32),
		socket:    filepath.Join(sockDir, "kild-"+shortID(instanceID)+"-"+randHex(3)+".sock"),
		transport: setTransport.Get(h.cfg, config.Instance), logLevel: setLogLevel.Get(h.cfg, config.Instance),
		maxLine: setLogMaxLine.Get(h.cfg, config.Instance), handshake: slowhost.Stretch(h.cfg, setHandshakeTimeout.Get(h.cfg, config.Instance)), sink: sink,
	}
	if def.Mode == ModeWasm {
		s.wasm, s.wasmErr = h.wasmOptions(def, instanceID, s.logLevel)
	}
	return s, nil
}

func (h *Host) stateDir(instanceID string) (string, error) {
	base := h.opts.StateDir
	if base == "" {
		base = setStateDir.Get(h.cfg, config.Instance)
	}
	if base == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			cache = os.TempDir()
		}
		base = filepath.Join(cache, "kild", "components")
	}
	dir := filepath.Join(base, safeName(instanceID))
	return dir, os.MkdirAll(dir, 0o700)
}

// probe is an unconfigured process answering GetInfo, validation and option
// lookups for a component that has no serving instance. Stopped when idle.
type probe struct {
	mu    sync.Mutex
	p     *proc
	timer *time.Timer
}

func (pr *probe) close() {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.timer != nil {
		pr.timer.Stop()
	}
	if pr.p != nil {
		stopProbe(pr.p)
		pr.p = nil
	}
}

func stopProbe(p *proc) {
	p.kill() // a probe holds no state worth draining
	<-p.done
	if p.cleanup != nil {
		p.cleanup()
	}
}

func (h *Host) withProbe(ctx context.Context, def Definition, f func(*proc) error) error {
	if h.ctx.Err() != nil {
		return errors.New("component host is closed")
	}
	h.mu.Lock()
	pr, ok := h.probes[def.ID]
	if !ok {
		pr = &probe{}
		h.probes[def.ID] = pr
	}
	h.mu.Unlock()

	pr.mu.Lock()
	if pr.p == nil || pr.p.exited() {
		probeID := "probe-" + safeName(def.ID)
		spec, err := h.startSpec(def, probeID, func(l LogLine) {
			h.log.Debug("probe: "+l.Msg, "component", def.ID, "level", l.Level)
		})
		if err != nil {
			pr.mu.Unlock()
			return err
		}
		p, err := start(ctx, spec)
		if err != nil {
			pr.mu.Unlock()
			return err
		}
		pr.p = p
	}
	p := pr.p
	idle := setProbeIdle.Get(h.cfg, config.Instance)
	if pr.timer == nil {
		pr.timer = time.AfterFunc(idle, func() {
			pr.mu.Lock()
			defer pr.mu.Unlock()
			if pr.p != nil {
				stopProbe(pr.p)
				pr.p = nil
			}
		})
	} else {
		pr.timer.Reset(idle)
	}
	pr.mu.Unlock()
	return f(p)
}

func newID() string { return "ci_" + randHex(8) }

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func shortID(id string) string {
	id = safeName(id)
	if len(id) > 12 {
		return id[len(id)-12:]
	}
	return id
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, s)
}

// withDefaults fills top-level fields the config leaves out with the schema
// defaults, so a partial config from the API starts like the form would.
func withDefaults(defaults, cfg json.RawMessage) (json.RawMessage, error) {
	var d, c map[string]json.RawMessage
	if err := json.Unmarshal(cfg, &c); err != nil || c == nil {
		return cfg, err
	}
	if err := json.Unmarshal(defaults, &d); err != nil {
		return cfg, err
	}
	for k, v := range d {
		if _, ok := c[k]; !ok {
			c[k] = v
		}
	}
	return json.Marshal(c)
}
