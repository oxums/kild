// Package config is Kild's settings system. Every tunable value in the server
// and the UI is a registered Def, never a literal in code.
//
// A value is resolved through layers, lowest first:
//
//	default → file (instance.yaml) → env (KILD_*) → stored overrides
//	                                                  instance → workspace → project → environment → user
//
// A file or env value replaces the default and locks the instance override (the
// UI shows "set by KILD_X"), but narrower scopes may still override it when the
// Def allows those scopes. Resolution reports where each value came from, so the
// UI can show "inherited from project".
package config

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Scope is where an override may be stored.
type Scope string

const (
	ScopeInstance    Scope = "instance"
	ScopeWorkspace   Scope = "workspace"
	ScopeProject     Scope = "project"
	ScopeEnvironment Scope = "environment"
	ScopeUser        Scope = "user"
)

// precedence: higher wins.
var scopeRank = map[Scope]int{ScopeInstance: 0, ScopeWorkspace: 1, ScopeProject: 2, ScopeEnvironment: 3, ScopeUser: 4}

// Kind is a value's type. Values travel as JSON.
type Kind string

const (
	Bool     Kind = "bool"
	Int      Kind = "int"
	Float    Kind = "float"
	String   Kind = "string"
	Duration Kind = "duration" // JSON: integer milliseconds
	Enum     Kind = "enum"
	Color    Kind = "color" // "#rrggbb" or "#rrggbbaa"
	JSON     Kind = "json"  // any JSON value; validated by the owner
)

// Def describes one setting.
type Def struct {
	Key         string   `json:"key"` // dotted, lowercase: "ui.canvas.wire.stiffness"
	Kind        Kind     `json:"kind"`
	Default     any      `json:"default"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Group       string   `json:"group"`             // defaults to the first two key segments
	Scopes      []Scope  `json:"scopes"`            // where overrides are allowed; instance is always allowed
	Min         *float64 `json:"min,omitempty"`     // Int, Float, Duration (ms)
	Max         *float64 `json:"max,omitempty"`     //
	Step        *float64 `json:"step,omitempty"`    // UI slider step
	Options     []string `json:"options,omitempty"` // Enum
	Unit        string   `json:"unit,omitempty"`    // "ms", "px", "bytes", "%"
	Client      bool     `json:"client"`            // sent to the UI and the public config API
	Secret      bool     `json:"secret,omitempty"`  // never returned, only "set"/"unset"
	Restart     bool     `json:"restart,omitempty"`
	Advanced    bool     `json:"advanced,omitempty"`
	Dangerous   bool     `json:"dangerous,omitempty"` // changing it needs confirmation in the UI
	Zero        string   `json:"zero,omitempty"`      // what 0 means, shown instead of it: "No limit"
	Widget      string   `json:"widget,omitempty"`    // a custom control in the UI: "ai-provider", "instance:<kind>" (a component instance picker)
	// Check validates a String or JSON value (as its text) beyond its kind; its error says what is wrong and the fix.
	Check func(string) error `json:"-"`
}

// EnvName is the environment variable that sets this key.
func (d *Def) EnvName() string {
	return "KILD_" + strings.NewReplacer(".", "_", "-", "_").Replace(strings.ToUpper(d.Key))
}

// Allows reports whether an override may be stored at scope.
func (d *Def) Allows(s Scope) bool { return s == ScopeInstance || slices.Contains(d.Scopes, s) }

// Normalize validates v against the Def and returns it in canonical form
// (float64 for numbers, string for strings, ms as float64 for durations).
func (d *Def) Normalize(v any) (any, error) {
	if raw, ok := v.(json.RawMessage); ok {
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("%s: %w", d.Key, err)
		}
	}
	fail := func(format string, a ...any) (any, error) {
		return nil, fmt.Errorf("%s: "+format, append([]any{d.Key}, a...)...)
	}
	switch d.Kind {
	case Bool:
		b, ok := v.(bool)
		if !ok {
			return fail("want a boolean")
		}
		return b, nil
	case Int, Float, Duration:
		n, ok := toFloat(v)
		if !ok {
			if s, isStr := v.(string); isStr && d.Kind == Duration {
				if days, ok := strings.CutSuffix(s, "d"); ok { // time.ParseDuration knows no days
					if f, err := strconv.ParseFloat(days, 64); err == nil {
						s = strconv.FormatFloat(f*24, 'f', -1, 64) + "h"
					}
				}
				dur, err := time.ParseDuration(s)
				if err != nil {
					return fail("want milliseconds or a duration like 300ms, 36h or 14d: %v", err)
				}
				n, ok = float64(dur.Milliseconds()), true
			}
		}
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
			return fail("want a number")
		}
		if d.Kind != Float && n != math.Trunc(n) {
			return fail("want a whole number")
		}
		if d.Min != nil && n < *d.Min {
			return fail("below the minimum %v", *d.Min)
		}
		if d.Max != nil && n > *d.Max {
			return fail("above the maximum %v", *d.Max)
		}
		return n, nil
	case String, Enum, Color:
		s, ok := v.(string)
		if !ok {
			return fail("want a string")
		}
		if d.Kind == Enum && !slices.Contains(d.Options, s) {
			return fail("want one of %s", strings.Join(d.Options, ", "))
		}
		if d.Kind == Color && !isHexColor(s) {
			return fail("want #rrggbb or #rrggbbaa")
		}
		if d.Check != nil {
			if err := d.Check(s); err != nil {
				return fail("%v", err)
			}
		}
		return s, nil
	case JSON:
		if d.Check != nil {
			raw, err := json.Marshal(v)
			if err == nil {
				err = d.Check(string(raw))
			}
			if err != nil {
				return fail("%v", err)
			}
		}
		return v, nil
	}
	return fail("unknown kind %q", d.Kind)
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func isHexColor(s string) bool {
	if !strings.HasPrefix(s, "#") || (len(s) != 7 && len(s) != 9) {
		return false
	}
	for _, c := range s[1:] {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}

// ---- registry ----

var (
	regMu sync.RWMutex
	reg   = map[string]*Def{}
)

// Register adds a Def. It panics on a duplicate key or an invalid default,
// because both are programming errors caught at startup.
func Register(d Def) *Def {
	if d.Key == "" || d.Key != strings.ToLower(d.Key) {
		panic("config: key must be lowercase and non-empty: " + d.Key)
	}
	if d.Group == "" {
		parts := strings.SplitN(d.Key, ".", 3)
		d.Group = strings.Join(parts[:min(2, len(parts))], ".")
	}
	if d.Title == "" {
		d.Title = d.Key
	}
	def, err := d.Normalize(d.Default)
	if err != nil {
		panic("config: invalid default: " + err.Error())
	}
	d.Default = def
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := reg[d.Key]; dup {
		panic("config: duplicate key " + d.Key)
	}
	reg[d.Key] = &d
	return &d
}

// Lookup returns the Def for key.
func Lookup(key string) (*Def, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	d, ok := reg[key]
	return d, ok
}

// Defs returns every Def sorted by key; clientOnly keeps the ones the UI may see.
func Defs(clientOnly bool) []*Def {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]*Def, 0, len(reg))
	for _, d := range reg {
		if !clientOnly || d.Client {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// ---- typed helpers: declare settings next to the code that uses them ----

type Option func(*Def)

func Desc(title, description string) Option {
	return func(d *Def) { d.Title, d.Description = title, description }
}
func Range(lo, hi float64) Option           { return func(d *Def) { d.Min, d.Max = &lo, &hi } }
func StepOf(s float64) Option               { return func(d *Def) { d.Step = &s } }
func UnitOf(u string) Option                { return func(d *Def) { d.Unit = u } }
func In(scopes ...Scope) Option             { return func(d *Def) { d.Scopes = scopes } }
func GroupOf(g string) Option               { return func(d *Def) { d.Group = g } }
func ClientVisible() Option                 { return func(d *Def) { d.Client = true } }
func IsSecret() Option                      { return func(d *Def) { d.Secret = true } }
func NeedsRestart() Option                  { return func(d *Def) { d.Restart = true } }
func IsAdvanced() Option                    { return func(d *Def) { d.Advanced = true } }
func IsDangerous() Option                   { return func(d *Def) { d.Dangerous = true } }
func ZeroMeans(label string) Option         { return func(d *Def) { d.Zero = label } }
func WidgetOf(w string) Option              { return func(d *Def) { d.Widget = w } }
func CheckedBy(f func(string) error) Option { return func(d *Def) { d.Check = f } }

func define(key string, k Kind, def any, opts []Option) *Def {
	d := Def{Key: key, Kind: k, Default: def}
	for _, o := range opts {
		o(&d)
	}
	return Register(d)
}

// Typed handles. Get resolves against a Chain through the given Resolver.
type (
	BoolSetting     struct{ *Def }
	IntSetting      struct{ *Def }
	FloatSetting    struct{ *Def }
	StringSetting   struct{ *Def }
	DurationSetting struct{ *Def }
)

func NewBool(key string, def bool, o ...Option) BoolSetting {
	return BoolSetting{define(key, Bool, def, o)}
}
func NewInt(key string, def int, o ...Option) IntSetting { return IntSetting{define(key, Int, def, o)} }
func NewFloat(key string, def float64, o ...Option) FloatSetting {
	return FloatSetting{define(key, Float, def, o)}
}
func NewString(key, def string, o ...Option) StringSetting {
	return StringSetting{define(key, String, def, o)}
}
func NewEnum(key, def string, options []string, o ...Option) StringSetting {
	return StringSetting{define(key, Enum, def, append(o, func(d *Def) { d.Options = options }))}
}
func NewColor(key, def string, o ...Option) StringSetting {
	return StringSetting{define(key, Color, def, o)}
}
func NewDuration(key string, def time.Duration, o ...Option) DurationSetting {
	return DurationSetting{define(key, Duration, float64(def.Milliseconds()), o)}
}

func (s BoolSetting) Get(r *Resolver, c Chain) bool     { return r.Resolve(s.Key, c).Value.(bool) }
func (s IntSetting) Get(r *Resolver, c Chain) int       { return int(r.Resolve(s.Key, c).Value.(float64)) }
func (s FloatSetting) Get(r *Resolver, c Chain) float64 { return r.Resolve(s.Key, c).Value.(float64) }
func (s StringSetting) Get(r *Resolver, c Chain) string { return r.Resolve(s.Key, c).Value.(string) }
func (s DurationSetting) Get(r *Resolver, c Chain) time.Duration {
	return time.Duration(r.Resolve(s.Key, c).Value.(float64)) * time.Millisecond
}

// ---- resolution ----

// Ref names one scope instance. ID is empty for ScopeInstance.
type Ref struct {
	Scope Scope  `json:"scope"`
	ID    string `json:"id,omitempty"`
}

// Chain lists the scopes that apply to a request, in any order. One that names a
// project may leave its workspace out: the resolver adds it (WorkspacesFrom).
type Chain []Ref

// Instance is the chain for instance-wide values (server internals).
var Instance = Chain{{Scope: ScopeInstance}}

// Override is one stored value.
type Override struct {
	Ref
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
	UpdatedBy string          `json:"updatedBy,omitempty"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

// Store persists overrides. ListOverrides must answer the whole chain in one
// query; the resolver caches per Ref and drops the cache on Invalidate.
type Store interface {
	ListOverrides(refs []Ref) ([]Override, error)
	SetOverride(o Override) error
	DeleteOverride(ref Ref, key string) error
}

// Source says which layer produced a value.
type Source string

const (
	FromDefault  Source = "default"
	FromFile     Source = "file"
	FromEnv      Source = "env"
	FromOverride Source = "override"
)

// Resolved is a value with its origin.
type Resolved struct {
	Key    string `json:"key"`
	Value  any    `json:"value,omitempty"`
	Source Source `json:"source"`
	Ref    *Ref   `json:"ref,omitempty"`    // set when Source is FromOverride
	Locked string `json:"locked,omitempty"` // env var or file that locks the instance value
	IsSet  bool   `json:"isSet,omitempty"`  // for secrets, which never carry Value to clients
	// Warning is only in the answer to a change.
	Warning string `json:"warning,omitempty" doc:"Only in the answer to a change that was saved: what it means for what runs now."`
}

// Resolver layers defaults, file, env and stored overrides. Safe for concurrent use.
type Resolver struct {
	store  Store
	file   map[string]any // from instance.yaml, already flattened to dotted keys
	getenv func(string) string

	mu    sync.RWMutex
	cache map[Ref]map[string]any
	gen   uint64 // bumped by Invalidate, so a load that raced a change is not cached
	subs  []func(Ref, string)

	workspaceOf atomic.Pointer[func(projectID string) (string, error)]
	workspaces  sync.Map // project id -> workspace id; a project never changes its workspace
}

// NewResolver builds a resolver. file holds dotted keys from instance.yaml; nil is fine.
func NewResolver(store Store, file map[string]any) *Resolver {
	return &Resolver{store: store, file: file, getenv: os.Getenv, cache: map[Ref]map[string]any{}}
}

// With is a resolver that answers as this one will once key has value at ref,
// or, for nil, once its override there is gone. It is for looking at a change
// before it is made: do not Set anything on it.
func (r *Resolver) With(ref Ref, key string, value any) (*Resolver, error) {
	w := whatIf{Store: r.store, ref: ref, key: key}
	if value != nil {
		d, ok := Lookup(key)
		if !ok {
			return nil, fmt.Errorf("unknown setting %q", key)
		}
		n, err := d.Normalize(value)
		if err != nil {
			return nil, err
		}
		w.value, _ = json.Marshal(n)
	}
	out := NewResolver(w, r.file)
	out.getenv = r.getenv
	out.workspaceOf.Store(r.workspaceOf.Load())
	return out, nil
}

type whatIf struct {
	Store
	ref   Ref
	key   string
	value json.RawMessage // nil: no override
}

func (w whatIf) ListOverrides(refs []Ref) ([]Override, error) {
	var out []Override
	if w.Store != nil {
		rows, err := w.Store.ListOverrides(refs)
		if err != nil {
			return nil, err
		}
		out = slices.DeleteFunc(rows, func(o Override) bool { return o.Ref == w.ref && o.Key == w.key })
	}
	if w.value != nil && slices.Contains(refs, w.ref) {
		out = append(out, Override{Ref: w.ref, Key: w.key, Value: w.value})
	}
	return out, nil
}

// WorkspacesFrom tells the resolver how to find a project's workspace. Without
// it, a chain that names only a project ignores what its workspace has set.
func (r *Resolver) WorkspacesFrom(f func(projectID string) (string, error)) { r.workspaceOf.Store(&f) }

// complete adds the workspace of a chain's project when the caller left it out.
// A project that cannot be read right now is asked for again the next time.
func (r *Resolver) complete(chain Chain) Chain {
	project := ""
	for _, ref := range chain {
		switch ref.Scope {
		case ScopeWorkspace:
			return chain
		case ScopeProject:
			project = ref.ID
		}
	}
	find := r.workspaceOf.Load()
	if project == "" || find == nil {
		return chain
	}
	ws, ok := r.workspaces.Load(project)
	if !ok {
		id, err := (*find)(project)
		if err != nil || id == "" {
			return chain
		}
		r.workspaces.Store(project, id)
		ws = id
	}
	return append(slices.Clone(chain), Ref{Scope: ScopeWorkspace, ID: ws.(string)})
}

// Resolve returns the value for key under chain. Unknown keys panic: they are
// programming errors. Store failures fall back to lower layers so a database
// hiccup never takes a setting away.
func (r *Resolver) Resolve(key string, chain Chain) Resolved { return r.resolve(key, chain, false) }

// Reveal is the server-side read of a secret setting's value (Resolve and
// everything sent to clients only say whether it is set).
func (s StringSetting) Reveal(r *Resolver, c Chain) string {
	v, _ := r.resolve(s.Key, c, true).Value.(string)
	return v
}

func (r *Resolver) resolve(key string, chain Chain, reveal bool) Resolved {
	d, ok := Lookup(key)
	if !ok {
		panic("config: unknown key " + key)
	}
	out := Resolved{Key: key, Value: d.Default, Source: FromDefault}
	if v, ok := r.file[key]; ok {
		if n, err := d.Normalize(v); err == nil {
			out = Resolved{Key: key, Value: n, Source: FromFile, Locked: "instance.yaml"}
		}
	}
	if s := r.getenv(d.EnvName()); s != "" {
		if n, err := d.Normalize(parseEnv(d, s)); err == nil {
			out = Resolved{Key: key, Value: n, Source: FromEnv, Locked: d.EnvName()}
		}
	}
	refs := slices.Clone(r.complete(chain))
	sort.SliceStable(refs, func(i, j int) bool { return scopeRank[refs[i].Scope] < scopeRank[refs[j].Scope] })
	byRef := r.overrides(refs)
	for _, ref := range refs {
		if ref.Scope == ScopeInstance && out.Locked != "" || !d.Allows(ref.Scope) {
			continue
		}
		if v, ok := byRef[ref][key]; ok {
			ref := ref
			out = Resolved{Key: key, Value: v, Source: FromOverride, Ref: &ref, Locked: out.Locked}
		}
	}
	if d.Secret && !reveal {
		out.IsSet, out.Value = out.Source != FromDefault || out.Value != "", nil
	}
	return out
}

// Refusal is a value that a setting cannot have. Resolve goes on without it.
type Refusal struct {
	Where string // "instance.yaml" or the environment variable
	Value any
	Err   error
}

// Refused lists what instance.yaml and the environment set d to and it cannot be.
func (r *Resolver) Refused(d *Def) []Refusal {
	var out []Refusal
	try := func(where string, v any) {
		_, err := d.Normalize(v)
		switch {
		case err == nil:
			return
		case d.Secret:
			v, err = nil, fmt.Errorf("%s: not valid, and not shown because it is a secret", d.Key)
		}
		out = append(out, Refusal{where, v, err})
	}
	if v, ok := r.file[d.Key]; ok {
		try("instance.yaml", v)
	}
	if s := r.getenv(d.EnvName()); s != "" {
		try(d.EnvName(), parseEnv(d, s))
	}
	return out
}

// ResolveAll resolves every Def (or every client Def) under chain in one store round trip.
func (r *Resolver) ResolveAll(chain Chain, clientOnly bool) []Resolved {
	chain = r.complete(chain)
	r.overrides(chain) // warm the cache in one query
	defs := Defs(clientOnly)
	out := make([]Resolved, len(defs))
	for i, d := range defs {
		out[i] = r.Resolve(d.Key, chain)
	}
	return out
}

// Warm reads the overrides of many scopes in one query, so resolving each of them after costs none.
func (r *Resolver) Warm(refs []Ref) { r.overrides(refs) }

func (r *Resolver) overrides(refs []Ref) map[Ref]map[string]any {
	r.mu.RLock()
	out := make(map[Ref]map[string]any, len(refs))
	var missing []Ref
	for _, ref := range refs {
		if m, ok := r.cache[ref]; ok {
			out[ref] = m
		} else {
			missing = append(missing, ref)
		}
	}
	gen := r.gen
	r.mu.RUnlock()
	if len(missing) == 0 || r.store == nil {
		return out
	}
	rows, err := r.store.ListOverrides(missing)
	if err != nil {
		return out // fall back to lower layers; do not cache the failure
	}
	fresh := make(map[Ref]map[string]any, len(missing))
	for _, ref := range missing {
		fresh[ref] = map[string]any{}
	}
	for _, o := range rows {
		d, ok := Lookup(o.Key)
		if !ok {
			continue // a removed setting; keep the row, ignore the value
		}
		if v, err := d.Normalize(o.Value); err == nil && fresh[o.Ref] != nil {
			fresh[o.Ref][o.Key] = v
		}
	}
	r.mu.Lock()
	for ref, m := range fresh {
		if r.gen == gen { // rows read before a concurrent Set must not outlive its Invalidate
			r.cache[ref] = m
		}
		out[ref] = m
	}
	r.mu.Unlock()
	return out
}

// Set validates and stores an override, then notifies subscribers.
func (r *Resolver) Set(ref Ref, key string, value any, by string) error {
	d, ok := Lookup(key)
	if !ok {
		return fmt.Errorf("unknown setting %q", key)
	}
	if !d.Allows(ref.Scope) {
		return fmt.Errorf("%s cannot be set at %s scope", key, ref.Scope)
	}
	if ref.Scope == ScopeInstance && r.Resolve(key, Instance).Locked != "" {
		return fmt.Errorf("%s is locked by %s", key, r.Resolve(key, Instance).Locked)
	}
	n, err := d.Normalize(value)
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(n)
	if err := r.store.SetOverride(Override{Ref: ref, Key: key, Value: raw, UpdatedBy: by, UpdatedAt: time.Now().UTC()}); err != nil {
		return err
	}
	r.Invalidate(ref, key)
	return nil
}

// Reset removes an override so the value falls back to the next layer.
func (r *Resolver) Reset(ref Ref, key string) error {
	if err := r.store.DeleteOverride(ref, key); err != nil {
		return err
	}
	r.Invalidate(ref, key)
	return nil
}

// Invalidate drops the cache for ref (call it when another process changed a
// value, e.g. on a Postgres NOTIFY) and tells subscribers.
func (r *Resolver) Invalidate(ref Ref, key string) {
	r.mu.Lock()
	delete(r.cache, ref)
	r.gen++
	subs := slices.Clone(r.subs)
	r.mu.Unlock()
	for _, f := range subs {
		f(ref, key)
	}
}

// OnChange registers f to run after any value changes (to publish a live event).
func (r *Resolver) OnChange(f func(ref Ref, key string)) {
	r.mu.Lock()
	r.subs = append(r.subs, f)
	r.mu.Unlock()
}

func parseEnv(d *Def, s string) any {
	switch d.Kind {
	case Bool:
		return s == "1" || strings.EqualFold(s, "true") || strings.EqualFold(s, "yes")
	case Int, Float:
		var f float64
		if _, err := fmt.Sscan(s, &f); err == nil {
			return f
		}
	case Duration:
		var f float64
		if _, err := fmt.Sscan(s, &f); err == nil && !strings.ContainsAny(s, "hmsµn") {
			return f
		}
		return s
	case JSON:
		var v any
		if json.Unmarshal([]byte(s), &v) == nil {
			return v
		}
	}
	return s
}

// Flatten turns nested maps from instance.yaml into dotted keys.
func Flatten(m map[string]any) map[string]any {
	out := map[string]any{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		if mm, ok := v.(map[string]any); ok {
			if _, known := Lookup(prefix); !known || prefix == "" {
				for k, vv := range mm {
					walk(strings.TrimPrefix(prefix+"."+k, "."), vv)
				}
				return
			}
		}
		out[prefix] = v
	}
	walk("", m)
	return out
}
