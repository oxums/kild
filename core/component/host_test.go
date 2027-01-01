package component_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/plugins/container/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const fastFake = `"pullSeconds":0.02,"startSeconds":0.02,"stopSeconds":0.02,"healthSeconds":0.02,"tickMillis":20`

func cfg(extra string) json.RawMessage {
	if extra != "" {
		extra = "," + extra
	}
	return json.RawMessage("{" + fastFake + extra + "}")
}

// fastSettings makes supervision quick enough for tests.
func fastSettings(t *testing.T, over map[string]any) *config.Resolver {
	t.Helper()
	r := config.NewResolver(config.NewMemStore(), nil)
	vals := map[string]any{
		"component.supervisor.backoff.base":       10,
		"component.supervisor.backoff.max":        50,
		"component.health.interval":               20,
		"component.health.timeout":                500,
		"component.supervisor.crashloop.restarts": 3,
		"component.drain.timeout":                 200,
		"component.stop.timeout":                  200,
	}
	for k, v := range over {
		vals[k] = v
	}
	for k, v := range vals {
		if err := r.Set(config.Ref{Scope: config.ScopeInstance}, k, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

type recorder struct {
	mu     sync.Mutex
	events []component.Event
}

func (r *recorder) add(e component.Event) {
	if e.Kind == component.EventLog {
		return
	}
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

func (r *recorder) states(id string) []component.State {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []component.State
	for _, e := range r.events {
		if e.Kind == component.EventState && e.InstanceID == id && (len(out) == 0 || out[len(out)-1] != e.Snapshot.State) {
			out = append(out, e.Snapshot.State)
		}
	}
	return out
}

// statesUntil waits for the recorded states to satisfy ok and returns them
// joined by commas. The host updates a snapshot before it emits the event, so
// Get can already show a state the recorder hasn't received yet.
func (r *recorder) statesUntil(t *testing.T, id string, ok func(states string) bool) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := strings.Join(toStrings(r.states(id)), ",")
		if ok(got) || time.Now().After(deadline) {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func newHost(t *testing.T, store component.Store, settings *config.Resolver, dir string) (*component.Host, *recorder) {
	t.Helper()
	if store == nil {
		store = component.NewMemStore()
	}
	if dir == "" {
		dir = t.TempDir()
	}
	h := component.New(component.Options{Store: store, Config: settings, StateDir: dir})
	h.Register(component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New})
	rec := &recorder{}
	h.OnEvent(rec.add)
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := h.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return h, rec
}

func waitFor(t *testing.T, h *component.Host, id, what string, cond func(component.Snapshot) bool) component.Snapshot {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, err := h.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if cond(s) {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; snapshot %+v", what, s)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func serving(s component.Snapshot) bool { return s.State == component.StateServing }

func create(t *testing.T, h *component.Host, config json.RawMessage) component.Snapshot {
	t.Helper()
	s, err := h.Create(context.Background(), component.CreateRequest{Component: fake.ID, Name: "Fake", Config: config})
	if err != nil {
		t.Fatal(err)
	}
	return waitFor(t, h, s.ID, "serving", serving)
}

func TestLifecycleIsObservable(t *testing.T) {
	h, rec := newHost(t, nil, fastSettings(t, nil), "")
	s := create(t, h, cfg(""))
	want := strings.Join(toStrings([]component.State{component.StateStarting, component.StateNegotiating, component.StateConfiguring, component.StateHealthy, component.StateServing}), ",")
	if got := rec.statesUntil(t, s.ID, func(st string) bool { return strings.HasSuffix(st, ",serving") }); got != want {
		t.Errorf("states %v, want %v", got, want)
	}
	if len(s.Contracts) != 2 || s.Contracts[1] != (component.Contract{Name: "container", Version: "1.0"}) {
		t.Errorf("negotiated %v", s.Contracts)
	}
	if s.Kind != "container" || s.Mode != component.ModeInProc || !s.Healthy {
		t.Errorf("snapshot %+v", s)
	}
	logs, _ := h.Logs(s.ID)
	if len(logs) == 0 {
		t.Error("no log lines captured")
	}
}

// A stop has nothing to wait for: not the second that net/http gives a connection that the host forgot to close.
func TestStopIsQuick(t *testing.T) {
	h, _ := newHost(t, nil, fastSettings(t, nil), "")
	best := time.Hour
	for range 3 { // a busy computer may be slow once
		s := create(t, h, cfg(""))
		from := time.Now()
		if err := h.Stop(t.Context(), s.ID); err != nil {
			t.Fatal(err)
		}
		waitFor(t, h, s.ID, "the stop", func(s component.Snapshot) bool { return s.State == component.StateStopped })
		best = min(best, time.Since(from))
	}
	if best > 900*time.Millisecond {
		t.Errorf("the quickest of three stops took %s", best)
	}
}

func TestKillIsRestartedWithBackoff(t *testing.T) {
	h, rec := newHost(t, nil, fastSettings(t, nil), "")
	s := create(t, h, cfg(""))
	if err := h.Kill(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	s = waitFor(t, h, s.ID, "restarted", func(s component.Snapshot) bool { return serving(s) && s.Restarts == 1 })
	if !strings.Contains(s.LastError, "killed") {
		t.Errorf("last error %q", s.LastError)
	}
	if states := rec.statesUntil(t, s.ID, func(st string) bool { return strings.Contains(st, "serving,backoff,starting") }); !strings.Contains(states, "serving,backoff,starting") {
		t.Errorf("states %v should go serving → backoff → starting", states)
	}
}

func TestCrashAfterIsRestarted(t *testing.T) {
	h, _ := newHost(t, nil, fastSettings(t, nil), "")
	s := create(t, h, cfg(`"chaos":{"crashAfterSeconds":0.05}`))
	waitFor(t, h, s.ID, "a restart", func(s component.Snapshot) bool { return s.Restarts >= 1 && serving(s) })
}

func TestCrashLoopDegradesAndAConfigFixRecovers(t *testing.T) {
	h, _ := newHost(t, nil, fastSettings(t, map[string]any{"component.supervisor.degraded.retry": 0}), "")
	s, err := h.Create(context.Background(), component.CreateRequest{Component: fake.ID, Config: cfg(`"chaos":{"crashOnStart":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	s = waitFor(t, h, s.ID, "degraded", func(s component.Snapshot) bool { return s.State == component.StateDegraded })
	if !strings.Contains(s.Reason, "crash loop") || s.Restarts < 4 || s.NextRetryAt != nil {
		t.Errorf("degraded snapshot %+v", s)
	}
	if _, err := h.Update(context.Background(), s.ID, component.UpdateRequest{Config: cfg("")}); err != nil {
		t.Fatal(err)
	}
	s = waitFor(t, h, s.ID, "recovered", serving)
	if s.Attempt != 0 {
		t.Errorf("attempt %d after recovery", s.Attempt)
	}
}

// A component whose host misses something says so, and starts by itself once that is there.
func TestUnfitHostIsLookedAtAgain(t *testing.T) {
	h, _ := newHost(t, nil, fastSettings(t, map[string]any{"component.supervisor.degraded.retry": 30}), "")
	var there atomic.Bool
	h.Register(component.Definition{ID: "c/late", Mode: component.ModeInProc, Factory: func(env *sdk.Env) (*sdk.Plugin, error) {
		p, err := fake.New(env)
		if err != nil {
			return nil, err
		}
		configure := p.Configure
		p.Info.ID, p.Configure = "c/late", func(ctx context.Context, raw json.RawMessage) error {
			if !there.Load() {
				return errors.New("incus is not installed")
			}
			return configure(ctx, raw)
		}
		return p, nil
	}})
	s, err := h.Create(context.Background(), component.CreateRequest{Component: "c/late", Config: cfg("")})
	if err != nil {
		t.Fatal(err)
	}
	s = waitFor(t, h, s.ID, "more tries than a crash loop takes", func(s component.Snapshot) bool { return s.State == component.StateDegraded && s.Restarts > 4 })
	if s.Reason != "incus is not installed" || s.NextRetryAt == nil {
		t.Errorf("degraded snapshot %+v", s)
	}
	there.Store(true)
	waitFor(t, h, s.ID, "it is there now", serving)
}

func TestUnhealthyIsRestarted(t *testing.T) {
	h, _ := newHost(t, nil, fastSettings(t, map[string]any{"component.health.failures": 2}), "")
	s, err := h.Create(context.Background(), component.CreateRequest{Component: fake.ID, Config: cfg(`"chaos":{"unhealthy":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	s = waitFor(t, h, s.ID, "a failed start", func(s component.Snapshot) bool { return s.Restarts >= 1 })
	if !strings.Contains(s.LastError, "health") {
		t.Errorf("last error %q should mention health", s.LastError)
	}
}

func TestInvalidConfigIsRejectedByPointer(t *testing.T) {
	h, _ := newHost(t, nil, fastSettings(t, nil), "")
	_, err := h.Create(context.Background(), component.CreateRequest{Component: fake.ID, Config: json.RawMessage(`{"cpuCores":"lots"}`)})
	var inv *component.InvalidConfigError
	if !errors.As(err, &inv) {
		t.Fatalf("got %v, want InvalidConfigError", err)
	}
	if inv.Diagnostics.Errors[0].Path != "/cpuCores" {
		t.Errorf("errors %v", inv.Diagnostics.Errors)
	}
	if len(h.List()) != 0 {
		t.Error("an invalid instance was created")
	}
}

func TestSecretsAreRedactedAndKept(t *testing.T) {
	store := component.NewMemStore()
	h, _ := newHost(t, store, fastSettings(t, nil), "")
	s := create(t, h, cfg(`"apiToken":"s3cret"`))
	red, err := h.Config(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(red.Config), "s3cret") || len(red.SecretsSet) != 1 || red.SecretsSet[0] != "/apiToken" {
		t.Errorf("redacted %s, set %v", red.Config, red.SecretsSet)
	}
	// The form sends the config back without the secret: it must be kept.
	if _, err := h.Update(context.Background(), s.ID, component.UpdateRequest{Config: cfg(`"nodeName":"renamed"`)}); err != nil {
		t.Fatal(err)
	}
	recs, _ := store.ListInstances(context.Background())
	if !strings.Contains(string(recs[0].Config), "s3cret") || !strings.Contains(string(recs[0].Config), "renamed") {
		t.Errorf("stored config %s", recs[0].Config)
	}
}

func TestReconfigureLive(t *testing.T) {
	st := component.NewMemStore()
	h, rec := newHost(t, st, fastSettings(t, nil), "")
	s := create(t, h, cfg(""))
	name := "Edge"
	s2, err := h.Update(context.Background(), s.ID, component.UpdateRequest{Name: &name, Config: cfg(`"nodeName":"edge-1"`)})
	if err != nil {
		t.Fatal(err)
	}
	if s2.Name != "Edge" || s2.State != component.StateServing || s2.Restarts != 0 {
		t.Errorf("after update %+v", s2)
	}
	if states := rec.statesUntil(t, s.ID, func(st string) bool { return strings.Contains(st, "serving,reconfiguring,serving") }); !strings.Contains(states, "serving,reconfiguring,serving") {
		t.Errorf("states %v", states)
	}
	// Fields a new config leaves out take the schema defaults, as on Create.
	if recs, _ := st.ListInstances(context.Background()); len(recs) != 1 || !strings.Contains(string(recs[0].Config), `"cpuCores":8`) {
		t.Errorf("partial update lost the defaults: %+v", recs)
	}
	// A config the component rejects at Configure keeps the old one.
	_, err = h.Update(context.Background(), s.ID, component.UpdateRequest{Config: json.RawMessage(`{"cpuCores":0}`)})
	if err == nil {
		t.Error("an out-of-range config was accepted")
	}
}

func TestStopStartPersists(t *testing.T) {
	store := component.NewMemStore()
	h, _ := newHost(t, store, fastSettings(t, nil), "")
	s := create(t, h, cfg(""))
	if err := h.Stop(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, s.ID, "stopped", func(s component.Snapshot) bool { return s.State == component.StateStopped && !s.Enabled })
	if recs, _ := store.ListInstances(context.Background()); recs[0].Enabled {
		t.Error("stop was not persisted")
	}
	c, _ := h.Conn(s.ID)
	_, err := containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL).List(context.Background(), connect.NewRequest(&containerv1.ListRequest{}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("call to a stopped instance: %v, want unavailable", err)
	}
	if err := h.StartInstance(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, s.ID, "serving again", serving)
	if recs, _ := store.ListInstances(context.Background()); !recs[0].Enabled {
		t.Error("start was not persisted")
	}
}

func TestDelete(t *testing.T) {
	h, rec := newHost(t, nil, fastSettings(t, nil), "")
	s := create(t, h, cfg(""))
	if err := h.Delete(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Get(s.ID); !errors.Is(err, component.ErrNotFound) {
		t.Errorf("get after delete: %v", err)
	}
	rec.mu.Lock()
	last := rec.events[len(rec.events)-1]
	rec.mu.Unlock()
	if last.Kind != component.EventDeleted {
		t.Errorf("last event %s, want deleted", last.Kind)
	}
}

// A host restart (new process, same store and state dir) brings instances back
// and the fake backend reattaches to its workloads.
func TestHostRestartRestoresInstancesAndWorkloads(t *testing.T) {
	store, dir := component.NewMemStore(), t.TempDir()
	settings := fastSettings(t, nil)
	h1 := component.New(component.Options{Store: store, Config: settings, StateDir: dir})
	h1.Register(component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New})
	if err := h1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := create(t, h1, cfg(""))
	c, _ := h1.Conn(s.ID)
	cl := containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL)
	res, err := cl.Apply(context.Background(), connect.NewRequest(&containerv1.ApplyRequest{Spec: &containerv1.WorkloadSpec{WorkloadId: "w1", Image: &containerv1.Image{Ref: "redis:7"}}}))
	if err != nil {
		t.Fatal(err)
	}
	if err := h1.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	h2, _ := newHost(t, store, settings, dir)
	waitFor(t, h2, s.ID, "serving after host restart", serving)
	c, _ = h2.Conn(s.ID)
	list, err := containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL).List(context.Background(), connect.NewRequest(&containerv1.ListRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Msg.Workloads) != 1 || list.Msg.Workloads[0].Handle != res.Msg.Workload.Handle {
		t.Errorf("workloads after restart %v", list.Msg.Workloads)
	}
}

func TestDescribeForTheCreateForm(t *testing.T) {
	h, _ := newHost(t, nil, fastSettings(t, nil), "")
	info, err := h.Describe(context.Background(), fake.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.SchemaIssues) > 0 {
		t.Errorf("c/fake schema issues: %v", info.SchemaIssues)
	}
	var defaults map[string]any
	_ = json.Unmarshal(info.Defaults, &defaults)
	if defaults["nodeName"] != "fake-node-1" || defaults["apiToken"] != nil {
		t.Errorf("defaults %v", defaults)
	}
	if len(info.SecretPaths) != 1 {
		t.Errorf("secret paths %v", info.SecretPaths)
	}
	opts, err := h.ResolveOptions(context.Background(), fake.ID, "", &componentv1.ResolveOptionsRequest{Rpc: "regions", Path: "/region"})
	if err != nil || len(opts) == 0 {
		t.Errorf("options %v, %v", opts, err)
	}
	test, err := h.TestConfig(context.Background(), fake.ID, "", json.RawMessage(`{"apiToken":"bad"}`))
	if err != nil || test.Ok {
		t.Errorf("test with a bad token: %v, %v", test, err)
	}
}

func toStrings(s []component.State) []string {
	out := make([]string, len(s))
	for i, x := range s {
		out[i] = string(x)
	}
	return out
}
