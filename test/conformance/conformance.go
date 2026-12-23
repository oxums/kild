// Package conformance is Kild's conformance kit: golden scenarios every
// component of a kind must pass. `kild conformance --kind <kind> <component>`
// runs them against a binary (process mode) or a built-in (in-process), and
// `go test` runs them against every fake.
//
// Design borrowed from the Kubernetes CRI validation suite (critest) and
// csi-sanity: scenarios talk to the component only through its public
// contract, run through the real host (so handshake, negotiation and
// supervision are exercised too), and each scenario cleans up after itself.
package conformance

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

var (
	setScenarioTimeout = config.NewDuration("conformance.scenario.timeout", 60*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Conformance: scenario timeout", "Longest a single conformance scenario may run."))
	setBuilderTimeout = config.NewDuration("conformance.scenario.builder_timeout", 20*time.Minute, config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Conformance: builder scenario timeout", "Longest a builder scenario may run. A first build on a cold cache downloads BuildKit and base images, so it is far longer than the other kinds'."))
	setStartTimeout = config.NewDuration("conformance.start.timeout", 60*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Conformance: start timeout", "How long the component under test may take to reach Serving, including after a restart."))
	setPollInterval = config.NewDuration("conformance.poll.interval", 50*time.Millisecond, config.UnitOf("ms"), config.Range(5, 10_000),
		config.Desc("Conformance: poll interval", "How often scenarios re-check a condition they wait for."))
)

// Scenario is one golden scenario.
type Scenario struct {
	Name        string
	Description string
	Run         func(t *T)
}

var (
	mu     sync.RWMutex
	suites = map[string][]Scenario{}
)

// Register adds scenarios for a kind ("component" applies to every kind).
func Register(kind string, s ...Scenario) {
	mu.Lock()
	defer mu.Unlock()
	suites[kind] = append(suites[kind], s...)
}

// Kinds lists the kinds with a suite, sorted.
func Kinds() []string {
	mu.RLock()
	defer mu.RUnlock()
	var out []string
	for k := range suites {
		if k != "component" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Scenarios returns the scenarios run for kind: the component suite, then the kind's.
func Scenarios(kind string) []Scenario {
	mu.RLock()
	defer mu.RUnlock()
	if kind == "component" {
		return append([]Scenario(nil), suites["component"]...)
	}
	return append(append([]Scenario(nil), suites["component"]...), suites[kind]...)
}

// Options for Run.
type Options struct {
	Kind       string               // contract under test: "container"; empty: the component's own kind
	Definition component.Definition // how to run the component
	// Config is merged over the schema defaults; nil runs the defaults.
	Config json.RawMessage
	// Filter keeps scenarios whose "kind/name" matches this regexp.
	Filter string
	// Settings resolves timeouts; nil: defaults and KILD_* env.
	Settings *config.Resolver
	Logger   *slog.Logger // host logs; nil discards them (component logs are shown when it fails to start)
	// FunctionManifest adapts the function suite's manifest for a runner that
	// takes no source files; FunctionArtifact is then the component it names.
	FunctionManifest func(*functionv1.Manifest)
	FunctionArtifact []byte
	// Report is called after each scenario, for live output.
	Report func(Result)
}

// Result is one scenario's outcome.
type Result struct {
	Kind     string        `json:"kind"`
	Scenario string        `json:"scenario"`
	Passed   bool          `json:"passed"`
	Skipped  bool          `json:"skipped"`
	Messages []string      `json:"messages,omitempty"`
	Duration time.Duration `json:"duration"`
}

// Run starts the component through a fresh host and runs every scenario.
// The error is only for setup failures; scenario failures are in the results.
func Run(ctx context.Context, o Options) ([]Result, error) {
	var filter *regexp.Regexp
	if o.Filter != "" {
		var err error
		if filter, err = regexp.Compile(o.Filter); err != nil {
			return nil, fmt.Errorf("filter: %w", err)
		}
	}
	settings := o.Settings
	if settings == nil {
		settings = config.NewResolver(nil, nil)
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil)) // expected failures (the restart scenario) would only be noise
	}
	dir, err := os.MkdirTemp("", "kild-conformance-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }() // best-effort temp cleanup

	h := component.New(component.Options{Config: settings, Logger: log, StateDir: dir, Wasm: wasmRunner()})
	h.Register(o.Definition)
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), setStartTimeout.Get(settings, config.Instance))
		defer cancel()
		_ = h.Close(cctx)
	}()
	if err := h.Start(ctx); err != nil {
		return nil, err
	}
	info, err := h.Describe(ctx, o.Definition.ID)
	if err != nil {
		return nil, err
	}
	if o.Kind == "" {
		o.Kind = info.Kind
	}
	if o.Kind != info.Kind {
		return nil, fmt.Errorf("%s is a %s component, not %s", info.ID, info.Kind, o.Kind)
	}
	if !hasSuite(o.Kind) {
		return nil, fmt.Errorf("no conformance suite for kind %q (known: %s)%s", o.Kind, strings.Join(Kinds(), ", "), onlyFull)
	}
	cfg, err := mergeConfig(info.Defaults, o.Config)
	if err != nil {
		return nil, err
	}
	snap, err := h.Create(ctx, component.CreateRequest{Component: o.Definition.ID, Name: "conformance", Config: cfg})
	if err != nil {
		return nil, fmt.Errorf("create instance: %w", err)
	}
	tg := &target{h: h, id: snap.ID, info: info, config: cfg, settings: settings, options: o}
	if err := tg.waitServing(ctx, 0); err != nil {
		logs, _ := h.Logs(snap.ID)
		return nil, fmt.Errorf("component did not start: %w%s", err, formatLogs(logs))
	}

	var results []Result
	for _, s := range Scenarios(o.Kind) {
		kind := o.Kind
		if contains(suites["component"], s.Name) {
			kind = "component"
		}
		if filter != nil && !filter.MatchString(kind+"/"+s.Name) {
			continue
		}
		r := tg.run(ctx, kind, s)
		results = append(results, r)
		if o.Report != nil {
			o.Report(r)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return results, ctx.Err()
}

func randID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func contains(s []Scenario, name string) bool {
	for _, x := range s {
		if x.Name == name {
			return true
		}
	}
	return false
}

func mergeConfig(defaults, over json.RawMessage) (json.RawMessage, error) {
	var base map[string]any
	if err := json.Unmarshal(defaults, &base); err != nil || base == nil {
		base = map[string]any{}
	}
	if len(over) > 0 {
		var o map[string]any
		if err := json.Unmarshal(over, &o); err != nil {
			return nil, fmt.Errorf("config must be a JSON object: %w", err)
		}
		deepMerge(base, o)
	}
	return json.Marshal(base)
}

func deepMerge(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				deepMerge(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
}

func formatLogs(logs []component.LogLine) string {
	if len(logs) == 0 {
		return ""
	}
	if len(logs) > 20 {
		logs = logs[len(logs)-20:]
	}
	var sb strings.Builder
	sb.WriteString("\nlast component log lines:")
	for _, l := range logs {
		fmt.Fprintf(&sb, "\n  %s %-5s %s", l.Time.Local().Format("15:04:05.000"), l.Level, l.Msg)
		if len(l.Attrs) > 0 {
			b, _ := json.Marshal(l.Attrs)
			sb.WriteString(" " + string(b))
		}
	}
	return sb.String()
}

// ---- the component under test ----

type target struct {
	h        *component.Host
	id       string
	info     *component.ComponentInfo
	config   json.RawMessage
	settings *config.Resolver
	options  Options
}

// waitServing waits until the instance serves with more than minRestarts restarts.
func (tg *target) waitServing(ctx context.Context, minRestarts int) error {
	ctx, cancel := context.WithTimeout(ctx, setStartTimeout.Get(tg.settings, config.Instance))
	defer cancel()
	poll := setPollInterval.Get(tg.settings, config.Instance)
	for {
		s, err := tg.h.Get(tg.id)
		if err != nil {
			return err
		}
		if s.State == component.StateServing && s.Restarts >= minRestarts {
			return nil
		}
		if s.State == component.StateDegraded {
			return fmt.Errorf("instance is degraded: %s", s.Reason)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("still %s after %s: %s", s.State, setStartTimeout.Get(tg.settings, config.Instance), s.Reason)
		case <-time.After(poll):
		}
	}
}

// timeout is the scenario budget for kind, and how to raise it.
func (tg *target) timeout(kind string) (time.Duration, string) {
	if kind == "builder" {
		return setBuilderTimeout.Get(tg.settings, config.Instance), "conformance.scenario.builder_timeout: a cold first build downloads BuildKit and base images; " +
			"rerun with --timeout 30m or KILD_CONFORMANCE_SCENARIO_BUILDER_TIMEOUT=30m"
	}
	return setScenarioTimeout.Get(tg.settings, config.Instance), "conformance.scenario.timeout: rerun with --timeout 5m or KILD_CONFORMANCE_SCENARIO_TIMEOUT=5m"
}

func (tg *target) run(ctx context.Context, kind string, s Scenario) Result {
	limit, raise := tg.timeout(kind)
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	t := &T{ctx: ctx, tg: tg}
	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				t.fail(fmt.Sprintf("panic: %v", r))
			}
			for i := len(t.cleanups) - 1; i >= 0; i-- {
				t.cleanups[i]()
			}
		}()
		s.Run(t)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		t.fail("timed out after " + limit.String() + " (" + raise + ")")
		<-done
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failed {
		if logs, err := tg.h.Logs(tg.id); err == nil && len(logs) > 0 {
			t.msgs = append(t.msgs, strings.TrimPrefix(formatLogs(logs), "\n"))
		}
	}
	return Result{Kind: kind, Scenario: s.Name, Passed: !t.failed, Skipped: t.skipped && !t.failed, Messages: t.msgs, Duration: time.Since(start)}
}

// T is what a scenario gets.
type T struct {
	ctx      context.Context
	tg       *target
	mu       sync.Mutex
	failed   bool
	skipped  bool
	msgs     []string
	cleanups []func()
}

// Context ends when the scenario times out.
func (t *T) Context() context.Context { return t.ctx }

// Conn reaches the component's kind services; it follows restarts.
func (t *T) Conn() component.Conn {
	c, err := t.tg.h.Conn(t.tg.id)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	return c
}

// Info is the component's described info (schemas, defaults…).
func (t *T) Info() *component.ComponentInfo { return t.tg.info }

// Config is the config the instance runs with.
func (t *T) Config() json.RawMessage { return t.tg.config }

// Host is the host running the component, for scenarios that test supervision.
func (t *T) Host() *component.Host { return t.tg.h }

// InstanceID is the instance under test.
func (t *T) InstanceID() string { return t.tg.id }

// Restart kills the component's process, as a crash would, and waits until
// the supervisor has it serving again.
func (t *T) Restart() {
	s, err := t.tg.h.Get(t.tg.id)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if err := t.tg.h.Kill(t.ctx, t.tg.id); err != nil {
		t.Fatalf("kill: %v", err)
	}
	if err := t.tg.waitServing(t.ctx, s.Restarts+1); err != nil {
		t.Fatalf("after restart: %v", err)
	}
}

// Eventually polls cond until it is true, failing with msg on timeout.
func (t *T) Eventually(within time.Duration, msg string, cond func() bool) {
	ctx, cancel := context.WithTimeout(t.ctx, within)
	defer cancel()
	poll := setPollInterval.Get(t.tg.settings, config.Instance)
	for !cond() {
		select {
		case <-ctx.Done():
			t.Fatalf("%s (waited %s)", msg, within)
		case <-time.After(poll):
		}
	}
}

// Cleanup runs f after the scenario, even when it fails.
func (t *T) Cleanup(f func()) { t.cleanups = append(t.cleanups, f) }

func (t *T) fail(msg string) {
	t.mu.Lock()
	t.failed = true
	t.msgs = append(t.msgs, msg)
	t.mu.Unlock()
}

// Errorf records a failure and continues.
func (t *T) Errorf(format string, a ...any) { t.fail(fmt.Sprintf(format, a...)) }

// Fatalf records a failure and ends the scenario.
func (t *T) Fatalf(format string, a ...any) {
	t.fail(fmt.Sprintf(format, a...))
	runtime.Goexit()
}

// Skipf ends the scenario as skipped (e.g. a capability the component lacks).
func (t *T) Skipf(format string, a ...any) {
	t.mu.Lock()
	t.skipped = true
	t.msgs = append(t.msgs, fmt.Sprintf(format, a...))
	t.mu.Unlock()
	runtime.Goexit()
}

// Logf adds a note to the result.
func (t *T) Logf(format string, a ...any) {
	t.mu.Lock()
	t.msgs = append(t.msgs, fmt.Sprintf(format, a...))
	t.mu.Unlock()
}

// Must fails the scenario on err.
func (t *T) Must(err error, what string) {
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// ErrFailed is returned by RunAll-style callers when any scenario failed.
var ErrFailed = errors.New("conformance failed")

// Summary counts results.
func Summary(rs []Result) (passed, failed, skipped int) {
	for _, r := range rs {
		switch {
		case r.Skipped:
			skipped++
		case r.Passed:
			passed++
		default:
			failed++
		}
	}
	return
}

func hasSuite(kind string) bool {
	mu.RLock()
	defer mu.RUnlock()
	return len(suites[kind]) > 0
}

// Discover runs a component just long enough to read its info. Use it to find
// the id of a binary before Run.
func Discover(ctx context.Context, def component.Definition, settings *config.Resolver) (*component.ComponentInfo, error) {
	dir, err := os.MkdirTemp("", "kild-discover-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }() // best-effort temp cleanup
	h := component.New(component.Options{Config: settings, StateDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Wasm: wasmRunner()})
	defer func() { _ = h.Close(context.Background()) }()
	if def.ID == "" {
		def.ID = "discover"
	}
	h.Register(def)
	return h.Describe(ctx, def.ID)
}
