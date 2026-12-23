package component

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"
)

// State is a component instance's lifecycle state (docs/04-component-system.md):
//
//	created → starting → handshake → negotiating → configuring → healthy → serving ⇄ reconfiguring
//	serving → draining → stopped
//	any failure → backoff → (restart) … crash loop → degraded
type State string

const (
	StateCreated       State = "created"       // record exists, never started
	StateStarting      State = "starting"      // spawning the process / in-process server
	StateHandshake     State = "handshake"     // waiting for the handshake line
	StateNegotiating   State = "negotiating"   // GetInfo, picking contract versions, migrating config
	StateConfiguring   State = "configuring"   // Configure
	StateHealthy       State = "healthy"       // first health check passed; Reconcile running
	StateServing       State = "serving"       // taking calls
	StateReconfiguring State = "reconfiguring" // applying a new config live
	StateDraining      State = "draining"      // finishing in-flight calls before stopping
	StateStopped       State = "stopped"       // not running, by request
	StateBackoff       State = "backoff"       // crashed; waiting before the next start
	StateDegraded      State = "degraded"      // crash loop or permanent error; see Reason
)

// Running reports whether the instance has a live process.
func (s State) Running() bool {
	switch s {
	case StateHealthy, StateServing, StateReconfiguring, StateDraining:
		return true
	}
	return false
}

// Mode is how an instance runs.
type Mode string

const (
	ModeProcess  Mode = "process"
	ModeInProc   Mode = "inproc"
	ModeExternal Mode = "external" // reserved
	ModeNative   Mode = "native"   // a C-ABI library run inside the kild-shim host process (D99)
	ModeWasm     Mode = "wasm"     // WebAssembly in an f-wasm process of its own, held to its permissions (D367, wasm.go)
)

// Record is the persisted instance. The database is the source of truth.
type Record struct {
	ID        string          `json:"id"`
	Component string          `json:"component"` // "c/fake"
	Name      string          `json:"name"`
	Config    json.RawMessage `json:"config"` // secrets included; the store encrypts them
	// SecretPaths are the JSON pointers of Config's secrets (x-secret), set by
	// the host on save so the store knows what to encrypt. nil when the
	// component's schema is not known yet. Not persisted.
	SecretPaths   []string  `json:"-"`
	ConfigVersion uint32    `json:"configVersion"`
	Enabled       bool      `json:"enabled"` // false: kept stopped
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// Store persists instance records. Agent B's core/store implements it; MemStore
// serves tests and dev mode. List is called once at start, so it must return
// everything in one query.
type Store interface {
	ListInstances(ctx context.Context) ([]Record, error)
	PutInstance(ctx context.Context, r Record) error
	DeleteInstance(ctx context.Context, id string) error
}

// ErrNotFound is returned for unknown instance or component ids.
var ErrNotFound = errors.New("not found")

// Contract is one negotiated contract version.
type Contract struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Snapshot is the observable state of one instance: what the API returns and
// what every state event carries.
type Snapshot struct {
	ID          string     `json:"id"`
	Component   string     `json:"component"`
	Name        string     `json:"name"`
	Kind        string     `json:"kind,omitempty"`
	Version     string     `json:"version,omitempty"` // the component's version
	Mode        Mode       `json:"mode"`
	State       State      `json:"state"`
	Since       time.Time  `json:"since"`               // when State was entered
	Reason      string     `json:"reason,omitempty"`    // why: "crashed: exit status 3", "crash loop: 6 crashes in 2m0s"
	LastError   string     `json:"lastError,omitempty"` // most recent failure, kept after recovery
	Healthy     bool       `json:"healthy"`
	Restarts    int        `json:"restarts"`              // total since the host started
	Attempt     int        `json:"attempt"`               // consecutive failed starts
	NextRetryAt *time.Time `json:"nextRetryAt,omitempty"` // in backoff or degraded
	StartedAt   *time.Time `json:"startedAt,omitempty"`   // of the running process
	PID         int        `json:"pid,omitempty"`
	Contracts   []Contract `json:"contracts,omitempty"`
	Enabled     bool       `json:"enabled"`
}

// EventKind names a host event. Agent C publishes them on the live topic
// component.<instanceId> with these kinds.
type EventKind string

const (
	EventState   EventKind = "component.state"   // Snapshot changed state (or health)
	EventLog     EventKind = "component.log"     // one log line
	EventCreated EventKind = "component.created" // Snapshot
	EventUpdated EventKind = "component.updated" // config or name changed; Snapshot
	EventDeleted EventKind = "component.deleted" // InstanceID only
)

// Event is what OnEvent subscribers receive.
type Event struct {
	Kind       EventKind `json:"kind"`
	InstanceID string    `json:"instanceId"`
	Time       time.Time `json:"time"`
	From       State     `json:"from,omitempty"` // EventState
	Snapshot   *Snapshot `json:"snapshot,omitempty"`
	Log        *LogLine  `json:"log,omitempty"`
}

// Topic is the live topic this event belongs on.
func (e Event) Topic() string { return "component." + e.InstanceID }

// Payload is the JSON body for a live Event: the snapshot or the log line.
func (e Event) Payload() []byte {
	var v any = map[string]string{"id": e.InstanceID}
	switch {
	case e.Snapshot != nil:
		v = e.Snapshot
	case e.Log != nil:
		v = e.Log
	}
	b, _ := json.Marshal(v)
	return b
}

// LogLine is one parsed line of component output.
type LogLine struct {
	Time   time.Time      `json:"time"`
	Level  string         `json:"level"` // "debug" | "info" | "warn" | "error"
	Msg    string         `json:"msg"`
	Attrs  map[string]any `json:"attrs,omitempty"`
	Stream string         `json:"stream"` // "stderr" (structured) | "stdout" | "host"
}

// MemStore is an in-memory Store.
type MemStore struct {
	mu   sync.Mutex
	rows map[string]Record
}

func NewMemStore() *MemStore { return &MemStore{rows: map[string]Record{}} }

func (m *MemStore) ListInstances(context.Context) ([]Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Record, 0, len(m.rows))
	for _, r := range m.rows {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b Record) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}

func (m *MemStore) PutInstance(_ context.Context, r Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[r.ID] = r
	return nil
}

func (m *MemStore) DeleteInstance(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, id)
	return nil
}
