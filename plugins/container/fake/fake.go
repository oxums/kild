// Package fake is c/fake: an in-memory container backend realistic enough to
// drive the UI. Workloads go through pull → start → running (→ healthy), write
// plausible log lines, and report CPU, memory and network numbers that drift
// smoothly over time. Everything is computed from timestamps and a per-workload
// seed, and the workload table is persisted in the state directory, so a
// restarted backend reattaches to its running workloads (Recover, List).
//
// Runtime hints for tests and demos: fake/exitAfter=5s (0s: exits as it
// starts, never running), fake/exitCode=1, fake/busy=true (Pause refuses:
// somebody always waits for an answer), fake/wantedAfter=2s (somebody wants it
// that long after a pause began),
// fake/oomAfter=30s, fake/failPull=true, fake/imageUser=1000:1000 (the
// image's USER, for volume initialisation: volumes.go), fake/lastWords=text
// (lines written to stderr as it exits), fake/prints=text (a line on stdout as
// it starts), fake/memoryBytes=1073741824 (how much memory it uses, of which
// nine tenths are its own and the rest files), fake/memoryPressure=60 (percent
// of the time it waits for memory).
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/plugins/internal/state"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "c/fake"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	NodeName          string    `json:"nodeName"`
	Region            string    `json:"region"`
	CPUCores          int       `json:"cpuCores"`
	MemoryGiB         float64   `json:"memoryGiB"`
	PullSeconds       float64   `json:"pullSeconds"`
	StartSeconds      float64   `json:"startSeconds"`
	StopSeconds       float64   `json:"stopSeconds"`
	HealthSeconds     float64   `json:"healthSeconds"`
	LogLinesPerMinute float64   `json:"logLinesPerMinute"`
	LogHistory        int       `json:"logHistory"`
	TickMillis        int       `json:"tickMillis"`
	Emulated          []string  `json:"emulatedArchitectures"`
	MaxMounts         int       `json:"maxMounts"`
	APIToken          string    `json:"apiToken"`
	WarmPool          bool      `json:"warmPool"`
	Pause             bool      `json:"pause"`
	Kernel            string    `json:"kernel"`
	Guest             string    `json:"guest"`
	TemplateMiB       float64   `json:"templateMiB"`
	GPUs              []string  `json:"gpus"`
	Chaos             sim.Chaos `json:"chaos"`
}

var instanceSchema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake container backend",
  "properties": {
    "nodeName": {"type": "string", "default": "fake-node-1", "minLength": 1, "maxLength": 63, "title": "Node name",
      "x-ui": {"group": "Node", "order": 1}},
    "region": {"type": "string", "default": "local", "title": "Region", "description": "Loaded from the node: shows a dynamic dropdown.",
      "x-ui": {"group": "Node", "order": 2, "widget": "select"}, "x-options": {"rpc": "regions", "dependsOn": ["nodeName"]}},
    "cpuCores": {"type": "integer", "default": 8, "minimum": 1, "maximum": 512, "title": "CPU cores reported", "x-ui": {"group": "Node", "order": 3}},
    "memoryGiB": {"type": "number", "default": 16, "minimum": 0.5, "maximum": 4096, "title": "Memory reported", "x-ui": {"group": "Node", "order": 4, "unit": "GiB"}},
    "apiToken": {"type": "string", "writeOnly": true, "x-secret": true, "title": "API token",
      "description": "A demo secret. The value \"bad\" makes Test connection fail.", "x-action": "test", "x-ui": {"group": "Node", "order": 5, "widget": "password"}},
    "pullSeconds": {"type": "number", "default": 1.2, "minimum": 0, "maximum": 600, "title": "Image pull time", "x-ui": {"group": "Timing", "unit": "s", "order": 10}},
    "startSeconds": {"type": "number", "default": 0.8, "minimum": 0, "maximum": 600, "title": "Start time", "x-ui": {"group": "Timing", "unit": "s", "order": 11}},
    "stopSeconds": {"type": "number", "default": 0.6, "minimum": 0, "maximum": 600, "title": "Stop time", "x-ui": {"group": "Timing", "unit": "s", "order": 12}},
    "healthSeconds": {"type": "number", "default": 2, "minimum": 0, "maximum": 600, "title": "Time to healthy", "x-ui": {"group": "Timing", "unit": "s", "order": 13}},
    "logLinesPerMinute": {"type": "number", "default": 40, "minimum": 0, "maximum": 6000, "title": "Log lines per minute", "x-ui": {"group": "Simulation", "order": 20}},
    "logHistory": {"type": "integer", "default": 1000, "minimum": 0, "maximum": 100000, "title": "Log lines kept", "x-ui": {"group": "Simulation", "order": 21, "advanced": true}},
    "maxMounts": {"type": "integer", "default": 3, "minimum": 1, "maximum": 16, "title": "Volumes per workload", "x-ui": {"group": "Node", "order": 6, "advanced": true}},
    "warmPool": {"type": "boolean", "default": false, "title": "Warm pool", "description": "Behave like a backend that starts sandboxes from templates (c/microvm).", "x-ui": {"group": "Warm pool", "order": 30, "advanced": true}},
    "pause": {"type": "boolean", "default": true, "title": "Can pause", "description": "Hold a sleeping workload instead of stopping it.", "x-ui": {"group": "Node", "order": 7, "advanced": true}},
    "kernel": {"type": "string", "default": "6.8.0-fake", "title": "Kernel reported", "description": "Snapshots with memory only fit the kernel they were saved under.", "x-ui": {"group": "Warm pool", "order": 31, "advanced": true}},
    "emulatedArchitectures": {"type": "array", "items": {"type": "string", "enum": ["amd64", "arm64", "riscv64"]}, "default": [], "title": "Emulated architectures", "x-ui": {"group": "Simulation", "order": 23, "advanced": true}},
    "gpus": {"type": "array", "items": {"type": "string", "pattern": "^(nvidia|amd|intel)/[^/]+/[0-9]+(/.+)?$"}, "default": [], "title": "Made-up GPUs", "description": "One for each: its maker, model and memory in GB, such as nvidia/GeForce RTX 4090/24. What is wrong with it may follow: nvidia/GeForce RTX 4090/24/it fell off the bus.", "x-ui": {"group": "Simulation", "order": 24, "advanced": true, "widget": "stringlist"}},
    "guest": {"type": "string", "default": "1", "title": "Guest version", "description": "A template made with another one still works, and a new one is made.", "x-ui": {"group": "Warm pool", "order": 32, "advanced": true}},
    "templateMiB": {"type": "number", "default": 200, "minimum": 0, "maximum": 1048576, "title": "Size of a template", "x-ui": {"group": "Warm pool", "order": 33, "unit": "MiB", "advanced": true}},
    "tickMillis": {"type": "integer", "default": 250, "minimum": 20, "maximum": 10000, "title": "Simulation tick", "x-ui": {"group": "Simulation", "order": 22, "unit": "ms", "advanced": true}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	b := &backend{env: env, chaos: sim.NewChaotic(env), workloads: map[string]*workload{}, volumes: map[string]string{}, checkpoints: map[string]*checkpoint{}, watchers: map[chan *containerv1.WatchResponse]watchFilter{}, stop: make(chan struct{})}
	if err := b.load(); err != nil {
		return nil, err
	}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "container", Version: "0.1.0", DisplayName: "Fake containers", Icon: "box",
			Description:    "Runs pretend workloads in memory, with live logs and metrics. For dev mode, UI work and tests.",
			Contracts:      map[string][]string{"container": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Provides: []string{"netns", "exec.tty", "restart-survival", "volume.dir", "pause"}, // volume.dir: it mounts (pretend) volumes as c/container does
		},
		Configure: b.configure,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(containerv1connect.NewContainerServiceHandler(b, opts...))
		},
		Test:           b.test,
		ResolveOptions: b.resolveOptions,
		Health:         b.chaos.Health,
		Close:          b.close,
	}, nil
}

type watchFilter map[string]bool // handles; empty = all

type backend struct {
	containerv1connect.UnimplementedContainerServiceHandler
	env   *sdk.Env
	cfg   sdk.Config[Config]
	chaos *sim.Chaotic

	mu          sync.Mutex
	workloads   map[string]*workload   // by handle
	volumes     map[string]string      // volume id → owner "uid:gid", set on first writable mount
	checkpoints map[string]*checkpoint // by id (checkpoint.go)
	watchers    map[chan *containerv1.WatchResponse]watchFilter
	ticking     bool
	stop        chan struct{}
	stopOnce    sync.Once
}

func (b *backend) configure(_ context.Context, raw json.RawMessage) error {
	c, err := b.cfg.Set(raw)
	if err != nil {
		return err
	}
	b.mu.Lock()
	if !b.ticking {
		b.ticking = true
		go b.tick()
	}
	b.mu.Unlock()
	b.env.Logger.Info("configured", "node", c.NodeName, "workloads", len(b.workloads))
	b.chaos.Apply(c.Chaos)
	return nil
}

func (b *backend) close() {
	b.chaos.Stop()
	b.stopOnce.Do(func() { close(b.stop) })
}

func (b *backend) test(_ context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	c, _ := sdk.Decode[Config](raw)
	steps := []*componentv1.TestStep{{Name: "Reach node " + c.NodeName, Ok: true, DurationMs: 12}}
	if c.APIToken == "bad" {
		steps = append(steps, &componentv1.TestStep{Name: "Authenticate", Ok: false, Message: "token rejected (401)", DurationMs: 31})
		return &componentv1.TestConfigResponse{Ok: false, Message: "The node rejected the API token.", Steps: steps}
	}
	steps = append(steps, &componentv1.TestStep{Name: "Authenticate", Ok: true, DurationMs: 27})
	return &componentv1.TestConfigResponse{Ok: true, Message: "Connected to " + c.NodeName, Steps: steps}
}

func (b *backend) resolveOptions(_ context.Context, req *componentv1.ResolveOptionsRequest) ([]*componentv1.Option, error) {
	if req.Rpc != "regions" {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("unknown options rpc %q", req.Rpc))
	}
	c, _ := sdk.Decode[Config](req.Config)
	all := []*componentv1.Option{
		{Value: "local", Label: "Local", Description: "This machine (" + c.NodeName + ")", Group: "Nearby"},
		{Value: "eu-west", Label: "EU West", Description: "Frankfurt", Group: "Europe"},
		{Value: "eu-north", Label: "EU North", Description: "Helsinki", Group: "Europe"},
		{Value: "us-east", Label: "US East", Description: "Virginia", Group: "Americas"},
		{Value: "ap-south", Label: "AP South", Description: "Mumbai", Group: "Asia", Disabled: true, DisabledReason: "No capacity on fake nodes"},
	}
	q := strings.ToLower(req.Query)
	out := all[:0:0]
	for _, o := range all {
		if q == "" || strings.Contains(strings.ToLower(o.Label+o.Value), q) {
			out = append(out, o)
		}
	}
	return out, nil
}

// ---- persistence ----

func (b *backend) statePath() string {
	if b.env.StateDir == "" {
		return ""
	}
	return filepath.Join(b.env.StateDir, "workloads.json")
}

type persisted struct {
	Workloads   []json.RawMessage      `json:"workloads"`
	Volumes     map[string]string      `json:"volumes,omitempty"`     // volume id → "uid:gid" (volumes.go)
	Checkpoints map[string]*checkpoint `json:"checkpoints,omitempty"` // checkpoint.go
}

func (b *backend) load() error {
	path := b.statePath()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var p persisted
	if err := json.Unmarshal(data, &p); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	for k, v := range p.Volumes {
		b.volumes[k] = v
	}
	for k, v := range p.Checkpoints {
		b.checkpoints[k] = v
	}
	now := time.Now()
	for _, raw := range p.Workloads {
		var w workload
		if err := json.Unmarshal(raw, &w); err != nil {
			return err
		}
		w.spec = &containerv1.WorkloadSpec{}
		if err := protojson.Unmarshal(w.SpecJSON, w.spec); err != nil {
			return err
		}
		w.lastState, w.lastHealth = w.state(now)
		b.workloads[w.Handle] = &w
	}
	b.env.Logger.Info("recovered workloads", "count", len(b.workloads))
	return nil
}

// save writes the table atomically. Callers hold b.mu.
func (b *backend) save() error {
	path := b.statePath()
	if path == "" {
		return nil
	}
	p := persisted{Volumes: b.volumes, Checkpoints: b.checkpoints}
	for _, w := range b.sorted() {
		w.SpecJSON, _ = protojson.Marshal(w.spec)
		raw, _ := json.Marshal(w)
		p.Workloads = append(p.Workloads, raw)
	}
	data, _ := json.Marshal(p)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return state.Rename(tmp, path)
}

func (b *backend) sorted() []*workload {
	out := make([]*workload, 0, len(b.workloads))
	for _, w := range b.workloads {
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedMs < out[j].CreatedMs || out[i].CreatedMs == out[j].CreatedMs && out[i].Handle < out[j].Handle
	})
	return out
}

// ---- simulation tick: turns time into Watch events ----

func (b *backend) tick() {
	for {
		d := time.Duration(max(20, b.cfg.Get().TickMillis)) * time.Millisecond
		select {
		case <-b.stop:
			return
		case <-time.After(d):
		}
		now := time.Now()
		b.mu.Lock()
		for _, w := range b.sorted() {
			st, h := w.state(now)
			if st != w.lastState {
				typ := containerv1.EventType_EVENT_TYPE_STATE
				if st == containerv1.WorkloadState_WORKLOAD_STATE_EXITED || st == containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
					typ = containerv1.EventType_EVENT_TYPE_EXITED
					if w.oom(now) {
						typ = containerv1.EventType_EVENT_TYPE_OOM
					}
				}
				w.lastState, w.lastHealth = st, h
				b.broadcast(typ, w, now)
				b.env.Logger.Debug("workload state", "handle", w.Handle, "state", st.String())
			} else if h != w.lastHealth {
				w.lastHealth = h
				b.broadcast(containerv1.EventType_EVENT_TYPE_HEALTH, w, now)
			}
		}
		b.mu.Unlock()
	}
}

// broadcast sends to every matching watcher. A watcher that cannot keep up is
// dropped (its stream ends), never allowed to block the backend. Callers hold b.mu.
func (b *backend) broadcast(typ containerv1.EventType, w *workload, now time.Time) {
	ev := &containerv1.WatchResponse{Type: typ, Workload: w.proto(now), TimeMs: now.UnixMilli()}
	for ch, f := range b.watchers {
		if len(f) > 0 && !f[w.Handle] {
			continue
		}
		select {
		case ch <- ev:
		default:
			delete(b.watchers, ch)
			close(ch)
		}
	}
}

func (b *backend) get(handle string) (*workload, error) {
	w, ok := b.workloads[handle]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no workload %q", handle))
	}
	return w, nil
}

func cloneSpec(s *containerv1.WorkloadSpec) *containerv1.WorkloadSpec {
	return proto.Clone(s).(*containerv1.WorkloadSpec)
}
