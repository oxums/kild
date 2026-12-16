// Package flags is Kild's platform feature flags (D100): switches that turn a
// surface on or off for the whole instance or for one project, declared in
// code next to the feature they gate.
//
// A flag is a boolean setting of the config system, so it inherits the
// layering (default → instance.yaml → KILD_* env → instance override →
// project override), the store, the live config.changed events and the
// settings UI. This package adds what makes it a flag: a stage, the list of
// every flag (generated from the declarations, never kept by hand) and one
// evaluation call. The shape follows OpenFeature's evaluation API (a flag key,
// a default, an evaluation context: here the config chain) without its
// provider machinery, which a single source of truth does not need.
//
// Declaring a new flag (the assistant, a beta screen):
//
//	var Assistant = flags.Define("assistant", false, flags.Beta,
//		"AI assistant", "The assistant panel that proposes changesets.")
//	…
//	if !Assistant.On(cfg, chain) { return errDisabled }   // chain: instance + project
//
// Turning an existing config switch into a listed flag, with no change to the
// code that reads it:
//
//	var _ = flags.Adopt(sandbox.SetEnabled, flags.Beta)
package flags

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/lu2000luk/kild/core/config"
)

// Stage is how far along the feature behind a flag is.
type Stage string

const (
	Experimental Stage = "experimental" // may change or go away; off by default
	Beta         Stage = "beta"         // complete, still being hardened
	Stable       Stage = "stable"       // the flag stays as an off switch
)

// Prefix is the config key prefix of flags made with Define.
const Prefix = "flags."

// Flag is one declared flag.
type Flag struct {
	Key     string // the config key: "flags.assistant", or an adopted one like "sandbox.enabled"
	Stage   Stage
	setting config.BoolSetting
}

// Def is the flag's config definition (title, description, default, scopes).
func (f *Flag) Def() *config.Def { return f.setting.Def }

// On evaluates the flag under chain (config.Instance, or instance plus a project ref).
func (f *Flag) On(r *config.Resolver, chain config.Chain) bool { return f.setting.Get(r, chain) }

// OnFor evaluates the flag for a project (projectID empty: instance level).
func (f *Flag) OnFor(r *config.Resolver, projectID string) bool { return f.On(r, Chain(projectID)) }

// PerProject reports whether a project may override the instance value.
func (f *Flag) PerProject() bool { return f.setting.Allows(config.ScopeProject) }

// Chain is the evaluation chain for a project; empty projectID: the instance alone.
func Chain(projectID string) config.Chain {
	if projectID == "" {
		return config.Instance
	}
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}}
}

var (
	mu  sync.RWMutex
	all = map[string]*Flag{}
)

// Define declares a new flag at config key "flags.<name>", settable per
// instance and per project, visible to the dashboard (so it can hide what is
// off). Call it from a package-level var; a duplicate panics.
func Define(name string, def bool, stage Stage, title, description string) *Flag {
	if name == "" || strings.ToLower(name) != name || strings.ContainsAny(name, " /") {
		panic(fmt.Sprintf("flags: name %q must be lowercase, dotted or dashed, without spaces or slashes", name))
	}
	s := config.NewBool(Prefix+name, def, config.Desc(title, description), config.In(config.ScopeProject),
		config.GroupOf("Feature flags"), config.ClientVisible())
	return add(&Flag{Key: s.Key, Stage: stage, setting: s})
}

// Adopt lists an existing boolean setting as a flag, so a surface already gated
// by a config entry shows on the Flags page without touching the code that
// reads it. The setting keeps its key, scopes and visibility.
func Adopt(s config.BoolSetting, stage Stage) *Flag {
	return add(&Flag{Key: s.Key, Stage: stage, setting: s})
}

func add(f *Flag) *Flag {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := all[f.Key]; dup {
		panic("flags: duplicate flag " + f.Key)
	}
	all[f.Key] = f
	return f
}

// Lookup finds a flag by its key ("flags.assistant", "sandbox.enabled") or a Define name ("assistant").
func Lookup(key string) (*Flag, bool) {
	mu.RLock()
	defer mu.RUnlock()
	if f, ok := all[key]; ok {
		return f, true
	}
	f, ok := all[Prefix+key]
	return f, ok
}

// All lists every declared flag, sorted by key.
func All() []*Flag {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]*Flag, 0, len(all))
	for _, f := range all {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}
