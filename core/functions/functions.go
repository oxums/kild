// Package functions runs Kild's functions (P3, docs/10): a function is a
// kind: function resource whose code lives in spec.function, deployed on a
// runner component (f/*) and triggered over HTTP, by schedule and by queue.
//
// Every trigger is an HTTP request to the function (the CloudEvents HTTP
// binding's binary mode, as Knative and OpenFaaS deliver events): schedule
// and queue deliveries carry x-kild-trigger and the deployment's trigger
// token, so the function's own HTTP route cannot fake them.
//
//   - Isolate runners (f/deno, f/workerd, f/wasm, f/fake) run the code themselves:
//     the deploy engine hands the deployment to DeployIsolate (the
//     deploy.DeployIsolate seam), and invocations go through the runner's
//     Invoke.
//   - Process runners (f/source, f/oci) plan a container when the function
//     is saved (PlanProcess); the engine builds and runs it like a service,
//     asleep when idle, and invocations are HTTP requests to it.
//
// Schedules are durable jobs (core/jobs), so one server fires each; queue
// consumers lease batches from core/queue, so a message is delivered at
// least once. Invocations are recorded (records of kind function.invocation)
// and published live (function.invocation on the environment topic).
package functions

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"golang.org/x/sync/singleflight"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/queue"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

var (
	SetInstance = config.NewString("functions.instance", "", scoped, config.GroupOf("Functions"), config.WidgetOf("instance:f"),
		config.Desc("Default function runner", "The runner instance (f/deno, f/workerd, f/wasm, f/source, f/oci) new functions use when they pick none. Empty: the runner marked default, or the only one."))
	SetFilesMax = config.NewInt("functions.files.max_bytes", 1<<20, config.UnitOf("B"), config.Range(1024, 64<<20), config.GroupOf("Functions"),
		config.Desc("Function code size", "The largest a function's files may add up to. Larger assets belong in a bucket."))
	SetTimeout = config.NewDuration("functions.invoke.timeout", 30*time.Second, config.UnitOf("ms"), config.Range(100, 3_600_000), scoped, config.GroupOf("Functions"),
		config.Desc("Invocation timeout", "How long one invocation may run when the function sets no timeout of its own."))
	SetMaxTimeout = config.NewDuration("functions.invoke.max_timeout", 30*time.Minute, config.UnitOf("ms"), config.Range(100, 24*3_600_000), config.GroupOf("Functions"),
		config.Desc("Longest invocation", "No invocation runs longer than this, whatever the function asks for."))
	SetMaxBody = config.NewInt("functions.http.max_body", 6<<20, config.UnitOf("B"), config.Range(1024, 1<<30), config.GroupOf("Functions"),
		config.Desc("Request body limit", "The largest request body an HTTP trigger passes to a function (and the largest response it returns)."))
	SetRetention = config.NewDuration("functions.invocations.retention", 90*24*time.Hour, config.UnitOf("ms"), config.Range(60_000, 365*24*3_600_000), config.GroupOf("Functions"),
		config.Desc("Invocation history", "How long invocations are kept for a function's Invocations tab."))
	SetRecordRate = config.NewInt("functions.invocations.max_per_second", 10, config.Range(0, 100_000), config.GroupOf("Functions"),
		config.Desc("Recorded HTTP invocations", "At most this many HTTP invocations per function and second are stored (every one is still shown live, and every failure, schedule and queue run is stored). Keeps a busy function from filling the database."))
	SetLogLines = config.NewInt("functions.invocations.log_lines", 50, config.Range(0, 1000), config.GroupOf("Functions"),
		config.Desc("Log lines per invocation", "How many of an invocation's log lines are kept with it."))
	SetReconcile = config.NewDuration("functions.reconcile.interval", 15*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000), config.GroupOf("Functions"), config.IsAdvanced(),
		config.Desc("Reconcile interval", "How often runners, schedules and queue consumers are checked against what is deployed (deploys also trigger a check at once)."))
	SetTimezone = config.NewString("functions.schedule.timezone", "UTC", scoped, config.GroupOf("Functions"),
		config.Desc("Schedule time zone", "The IANA time zone schedules use when they name none, e.g. Europe/Rome."))
	SetMissedGrace = config.NewDuration("functions.schedule.missed_grace", time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3_600_000), config.GroupOf("Functions"),
		config.Desc("Missed firing grace", "A firing that starts later than this (Kild was down or busy) counts as missed: schedules set to skip it do."))
	SetBatchSize = config.NewInt("functions.queue.batch_size", 10, config.Range(1, 1000), scoped, config.GroupOf("Functions"),
		config.Desc("Queue batch size", "Messages per invocation when a queue trigger sets none."))
	SetTokenKey = config.NewString("functions.trigger.token_key", "", config.IsSecret(), config.IsAdvanced(), config.GroupOf("Functions"),
		config.Desc("Trigger token key", "Signs the token that tells a function a schedule or queue delivery is Kild's. Generated on first start. Changing it changes every token: redeploy functions afterwards."))
)

// Errors with what to do about them.
var (
	ErrNoRunner    = errors.New("no function runner is set up: add one in Settings → Components (f/deno runs TypeScript in isolates; f/source builds nine languages, among them Node, Python, Go and Java)")
	ErrPaused      = errors.New("the function is paused: it runs nothing until it is resumed (Resume in its deployment's menu, or POST /v1/resources/{id}/resume); scheduled firings are skipped meanwhile and queue messages wait")
	ErrNotDeployed = errors.New("the function has no running deployment: deploy it first (Deploy in its editor, or POST /v1/functions/{id}/deploy)")
)

// Service is the functions runtime of one server.
type Service struct {
	Config *config.Resolver
	Store  store.Store
	Engine *deploy.Engine
	Queue  queue.Queue
	Log    *slog.Logger
	Logs   func(resID, depID, stream string, lines ...string) // the server's log buffer (live and HTTP streams)
	// LogLines is Logs with each line's own level, trace and attributes (a
	// function's tagged output, D130); nil: Logs with the texts.
	LogLines func(resID, depID, stream string, lines []LogLine)
	// OTEL is the OTEL_* variables of the OTLP receiver for an isolate
	// function on this host (nil: the receiver is off or not injected).
	OTEL func(projectID, envID, resID, depID, name string) map[string]string
	// WorkflowEnv is what a deployment with Workflows turned on needs to know
	// (core/api/ops_workflows.go), here for isolates; nil: nothing.
	WorkflowEnv func(projectID, envID, resID, depID string, r *domain.Resource) map[string]string
	// Spans takes Kild's invocation spans (the telemetry pipeline); nil: none are sent.
	Spans   func(sp ...*telemetryv1.Span)
	Publish func(domain.Event) // ephemeral events
	HTTP    *http.Client       // to process-tier functions; nil: a default
	// ImageFiles reads a fetched function's code out of the image its fetch
	// built (registry.Registry.ImageFiles); nil: the registry is off (source.go).
	ImageFiles func(ctx context.Context, ref, dir, arch string, lim registry.FileLimits) ([]registry.ImageFile, string, []string, error)
	Artifacts  ArtifactStore // components of WebAssembly functions (artifact.go); nil: the registry is off
	Images     ImageStore    // toolchains and compiles (toolchains.go, compile.go); nil: the registry is off
	// CompiledDir is where compiled code for the runners is kept (compiled.go); empty: every runner compiles for itself.
	CompiledDir string
	Data        *DataAPI // the functions' way to the data API (token.go); nil: they get no tokens

	key     []byte
	keyOnce sync.Once
	kick    chan struct{}
	mu      sync.Mutex
	conns   map[string]functionv1connect.FunctionServiceClient
	caps    map[string]*functionv1.Capabilities // each runner's, as last asked
	exps    map[string][]string                 // what each function's component exports, as its runner last said
	egress  map[string]sentEgress               // what runners that enforce egress were given (egress.go)
	cons    map[string]*consumer                // queue consumers by key
	fires   map[string]bool                     // schedule firings running here
	rate    map[string]*window                  // recorded HTTP invocations per function this second
	counts  map[string]*Count                   // every invocation since this server started, per function
	booked  map[string]bool                     // schedule firings this server has booked
	gw      gateway                             // isolate functions' domains (gateway.go)
	srv     servingCache                        // Serving's answers (fastpath.go)
	recw    recordWriter                        // invocation records, after the answer (fastpath.go)
	door    door                                // where runners pass on requests to the data API (token.go)

	egressLocks sync.Map // runner/function → *sync.Mutex
	streams     sync.Map // runner → *fnstream.Client (stream.go)
	forks       sync.Map // environment → forkSeen (token.go)
	copies      sync.Map // development copy → tokenFor (token.go)
	asking      singleflight.Group
	sharing     singleflight.Group // shared compiled code being made (compiled.go)
	late        sync.WaitGroup     // streamed invocations being recorded, toolchains being got

	toolMu   sync.Mutex
	gets     map[string]*getting // toolchains on their way, by language
	getErrs  map[string]string   // why the last Get of a language failed
	stopping bool                // Kild ends: no more of them
	compMu   sync.Mutex
	turns    map[string]*compiling // running compiles, by function and user
	comps    map[string]compiled   // the last good compile of each function
}

// Count is how many times a function ran since this server started (every
// invocation, recorded or not): the Metrics tab's invocation chart.
type Count struct {
	EnvironmentID string
	Total, Failed uint64
	HTTP          uint64 // invocations by an HTTP request
}

// Counts is a copy of every function's Count.
func (s *Service) Counts() map[string]Count {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]Count, len(s.counts))
	for id, c := range s.counts {
		out[id] = *c
	}
	return out
}

func (s *Service) count(fid, envID string, failed, http bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.counts == nil {
		s.counts = map[string]*Count{}
	}
	c := s.counts[fid]
	if c == nil {
		c = &Count{EnvironmentID: envID}
		s.counts[fid] = c
	}
	c.Total++
	if http {
		c.HTTP++
	}
	if failed {
		c.Failed++
	}
}

type window struct {
	sec int64
	n   int
}

// New wires the service: the deploy seam, the schedule job and the commit
// hook that reconciles after every deployment change.
func New(s *Service, runner *jobs.Runner) *Service {
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.Logs == nil {
		s.Logs = func(string, string, string, ...string) {}
	}
	if s.Publish == nil {
		s.Publish = func(domain.Event) {}
	}
	if s.HTTP == nil {
		s.HTTP = processClient()
	}
	s.kick = make(chan struct{}, 1)
	s.conns, s.cons, s.fires, s.rate, s.booked = map[string]functionv1connect.FunctionServiceClient{}, map[string]*consumer{}, map[string]bool{}, map[string]*window{}, map[string]bool{}
	deploy.IsolateFunction = func(r *domain.Resource) bool { return Of(r).Tier == TierIsolate }
	deploy.DeployIsolate = s.deployIsolate
	deploy.FetchFunction, deploy.FetchedFunction = s.plan, s.fetched
	deploy.FunctionEndpoint = func(*domain.Deployment) string { return s.gatewayEndpoint() }
	if runner != nil {
		runner.Handle(JobSchedule, s.scheduleJob)
	}
	s.Store.AfterCommit(s.onCommit)
	return s
}

// processClient calls the containers of process functions. It follows no
// redirect: that is for whoever called the function, and Kild itself reaches
// addresses a function must not (this server's own, metadata services).
func processClient() *http.Client {
	return &http.Client{
		Transport:     &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, MaxIdleConnsPerHost: 16},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// onCommit follows deployment changes: what serves may differ (the Serving
// cache goes), and a reconcile runs soon.
func (s *Service) onCommit(c store.Commit) {
	if deploymentChanged(c) {
		s.srv.clear()
	}
	for _, ev := range c.Events {
		if ev.Kind == "deployment.state" || ev.Kind == "deployment.created" {
			s.Kick()
			return
		}
	}
}

// Kick asks for a reconcile soon (coalesced).
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// TokenKey loads (or generates and stores) the trigger token key.
func (s *Service) TokenKey() []byte {
	s.keyOnce.Do(func() {
		k := SetTokenKey.Reveal(s.Config, config.Instance)
		if k == "" {
			b := make([]byte, 32)
			_, _ = rand.Read(b)
			k = hex.EncodeToString(b)
			if err := s.Config.Set(config.Ref{Scope: config.ScopeInstance}, SetTokenKey.Key, k, "system"); err != nil {
				s.Log.Warn("could not store the function trigger token key; trigger tokens change at the next restart", "err", err)
			}
		}
		s.key = []byte(k)
	})
	return s.key
}

// Token is the trigger token of a function: Kild's deliveries carry it.
func (s *Service) Token(envID, resID string) string {
	m := hmac.New(sha256.New, s.TokenKey())
	m.Write([]byte("kild-function-trigger\x00" + envID + "\x00" + resID))
	return hex.EncodeToString(m.Sum(nil)[:20])
}

// Client reaches a runner instance.
func (s *Service) Client(id string) (functionv1connect.FunctionServiceClient, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.conns[id]; c != nil {
		return maskedClient{c}, nil
	}
	conn, err := s.Engine.Components().Conn(id)
	if err != nil {
		return nil, fmt.Errorf("function runner %s is not running (%v): start it in Settings → Components, or pick another runner", id, err)
	}
	c := functionv1connect.NewFunctionServiceClient(conn.HTTPClient, conn.BaseURL)
	s.conns[id] = c
	return maskedClient{c}, nil
}

// Runners lists the runner instances.
func (s *Service) Runners(ctx context.Context) ([]*domain.ComponentInstance, error) {
	return s.Engine.Components().Instances(ctx, Kind)
}

// Runner resolves the runner instance of r: its binding, the document's,
// functions.instance, the default instance, or the only enabled one.
func (s *Service) Runner(ctx context.Context, chain config.Chain, doc *domain.Document, r *domain.Resource) (string, error) {
	if r != nil && r.Bindings[Aspect] != "" {
		return r.Bindings[Aspect], nil
	}
	if doc != nil && doc.Bindings[Aspect] != "" {
		return doc.Bindings[Aspect], nil
	}
	if chain == nil {
		chain = config.Instance
	}
	if id := SetInstance.Get(s.Config, chain); id != "" {
		return id, nil
	}
	list, err := s.Runners(ctx)
	if err != nil {
		return "", err
	}
	var enabled []*domain.ComponentInstance
	for _, ci := range list {
		if ci.IsDefault && ci.Enabled {
			return ci.ID, nil
		}
		if ci.Enabled {
			enabled = append(enabled, ci)
		}
	}
	if len(enabled) == 1 {
		return enabled[0].ID, nil
	}
	if len(enabled) > 1 {
		return "", fmt.Errorf("%w: several function runners and none is the default: pick one for this function, or mark one default in Settings → Components", store.ErrInvalid)
	}
	return "", fmt.Errorf("%w: %w", store.ErrInvalid, ErrNoRunner)
}

// Capabilities asks a runner what it runs.
func (s *Service) Capabilities(ctx context.Context, runner string) (*functionv1.Capabilities, error) {
	c, err := s.Client(runner)
	if err != nil {
		return nil, err
	}
	res, err := c.GetCapabilities(ctx, connect.NewRequest(&functionv1.GetCapabilitiesRequest{}))
	if err != nil {
		return nil, fmt.Errorf("function runner %s: %w", runner, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.caps == nil {
		s.caps = map[string]*functionv1.Capabilities{}
	}
	s.caps[runner] = res.Msg.Capabilities
	return res.Msg.Capabilities, nil
}

// lastCaps is Capabilities as last asked: the reconciler asks every functions.reconcile.interval.
func (s *Service) lastCaps(ctx context.Context, runner string) (*functionv1.Capabilities, error) {
	s.mu.Lock()
	c := s.caps[runner]
	s.mu.Unlock()
	if c != nil {
		return c, nil
	}
	return s.Capabilities(ctx, runner)
}

// Exports is what function resID's component answers (http, schedule, queue); nil when its runner does not say.
func (s *Service) Exports(resID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exps[resID]
}

func (s *Service) setExports(resID string, exports []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exps == nil {
		s.exps = map[string][]string{}
	}
	if len(exports) == 0 {
		delete(s.exps, resID)
		return
	}
	s.exps[resID] = exports
}

// maxWait is how long a call to runner may wait for a free place on top of its timeout.
func (s *Service) maxWait(ctx context.Context, runner string) time.Duration {
	caps, _ := s.lastCaps(ctx, runner) // unknown: the call itself says what is wrong
	return time.Duration(caps.GetMaxWaitMs()) * time.Millisecond
}

// Manifest is what a runner with caps gets for function resID of envID.
func (s *Service) Manifest(ctx context.Context, caps *functionv1.Capabilities, projectID, envID, resID, version string, r *domain.Resource, env map[string]string) (*functionv1.Manifest, error) {
	m, _, err := s.manifest(ctx, caps, projectID, envID, resID, version, r, env)
	return m, err
}

// manifest is Manifest, and the tunnel the function's traffic must take (egress.go).
func (s *Service) manifest(ctx context.Context, caps *functionv1.Capabilities, projectID, envID, resID, version string, r *domain.Resource, env map[string]string) (*functionv1.Manifest, *networkv1.EgressPath, error) {
	m, err := s.bareManifest(projectID, envID, resID, version, r, env)
	if err != nil || Of(r).Tier != TierIsolate {
		return m, nil, err
	}
	path, err := s.setEgress(ctx, caps, m, r)
	if err != nil {
		return nil, nil, fmt.Errorf("egress: %w", err)
	}
	return m, path, nil
}

// bareManifest is manifest without the egress policy.
func (s *Service) bareManifest(projectID, envID, resID, version string, r *domain.Resource, env map[string]string) (*functionv1.Manifest, error) {
	sp := Of(r)
	if s.WorkflowEnv != nil && sp.Tier == TierIsolate {
		env = maps.Clone(env)
		if env == nil {
			env = map[string]string{}
		}
		maps.Copy(env, s.WorkflowEnv(projectID, envID, unversioned(resID), version, r))
	}
	m := &functionv1.Manifest{FunctionId: resID, ProjectId: projectID, EnvironmentId: envID, Name: r.Name, Entry: sp.Entry, Preset: sp.Preset,
		Env: env, Image: sp.Image, Port: uint32(max(sp.Port, 0)), CompatibilityDate: sp.CompatibilityDate, Version: version, //nolint:gosec // checked range
		TriggerToken: s.Token(envID, unversioned(resID)),
		Limits: &functionv1.Limits{TimeoutMs: uint32(max(sp.Limits.TimeoutMs, 0)), MemoryBytes: uint64(max(sp.Limits.MemoryMb, 0)) << 20, Concurrency: uint32(max(sp.Limits.Concurrency, 0)),
			Fuel: uint64(max(sp.Limits.Fuel, 0)), Reuse: sp.Limits.Reuse}, //nolint:gosec // checked range
		Permissions: &functionv1.Permissions{Net: sp.Permissions.Net, Env: sp.Permissions.Env, Read: sp.Permissions.Read, Write: sp.Permissions.Write}}
	files := sp.Files
	if sp.Artifact != nil { // what they were compiled to runs
		files, m.Entry = nil, ""
	}
	for _, f := range files {
		b, err := f.Bytes()
		if err != nil {
			return nil, fmt.Errorf("%w: %s is not valid base64: %v", store.ErrInvalid, f.Path, err)
		}
		m.Files = append(m.Files, &functionv1.File{Path: f.Path, Content: b})
	}
	if a := sp.Artifact; a != nil {
		m.Artifact = &functionv1.Artifact{Digest: a.Digest, Size: uint64(max(a.Size, 0)), MediaType: mediaWasm, Ref: artifactRepo(strings.TrimSuffix(unversioned(resID), devSuffix)) + "@" + a.Manifest,
			Native: slices.Contains(s.trusted(), a.Digest)} //nolint:gosec // not negative
	}
	return m, nil
}

// Validate asks the runner to check the function.
func (s *Service) Validate(ctx context.Context, runner string, m *functionv1.Manifest) (errs, warns []string, err error) {
	c, err := s.Client(runner)
	if err != nil {
		return nil, nil, err
	}
	res, err := c.Validate(ctx, connect.NewRequest(&functionv1.ValidateRequest{Manifest: m}))
	if err != nil {
		return nil, nil, fmt.Errorf("function runner %s: %w", runner, err)
	}
	for _, e := range res.Msg.Diagnostics.GetErrors() {
		errs = append(errs, strings.TrimPrefix(e.Path+": ", ": ")+e.Message)
	}
	for _, w := range res.Msg.Diagnostics.GetWarnings() {
		warns = append(warns, strings.TrimPrefix(w.Path+": ", ": ")+w.Message)
	}
	return errs, warns, nil
}

// PlanProcess asks a process runner for its plan and writes it into r: the
// image (f/oci) or an inline Dockerfile (f/source) the engine builds, the
// port, and asleep when idle, so the engine deploys it like a service.
func (s *Service) PlanProcess(ctx context.Context, runner string, m *functionv1.Manifest, r *domain.Resource) error {
	c, err := s.Client(runner)
	if err != nil {
		return err
	}
	res, err := c.Deploy(ctx, connect.NewRequest(&functionv1.DeployRequest{Manifest: m}))
	if err != nil {
		return explain(runner, err)
	}
	return ApplyPlan(r, res.Msg.Plan)
}

// ApplyPlan writes a process plan into a function resource's service spec.
func ApplyPlan(r *domain.Resource, p *functionv1.ProcessPlan) error {
	if p == nil || (p.Image == "") == (p.DockerfileInline == "") {
		return errors.New("the runner returned no plan (an image or an inline Dockerfile): it is not a process-tier runner")
	}
	spec := map[string]any{}
	if len(r.Spec) > 0 {
		if err := json.Unmarshal(r.Spec, &spec); err != nil {
			return err
		}
	}
	cfg, _ := spec["config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}
	if p.Image != "" {
		spec["source"] = map[string]any{"image": p.Image}
		delete(cfg, "dockerfileInline")
		delete(cfg, "builder")
	} else {
		delete(spec, "source")
		cfg["builder"], cfg["dockerfileInline"] = "dockerfile", p.DockerfileInline
	}
	if _, set := cfg["sleepWhenIdle"]; !set {
		cfg["sleepWhenIdle"] = true // scale to zero: the activator wakes it on the next request or trigger
	}
	spec["config"] = cfg
	raw, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	r.Spec = raw
	if p.Port > 0 {
		if r.Variables == nil {
			r.Variables = map[string]domain.Variable{}
		}
		r.Variables["PORT"] = domain.Variable{Value: strconv.Itoa(int(p.Port))}
	}
	// The plan's own variables (KILD_*) are reserved names in the document: WorkloadEnv adds them.
	return nil
}

// WorkloadEnv adds a process-tier function's own variables to its containers
// (chained onto deploy.WorkloadEnv): KILD_FUNCTION_ID and the trigger token.
// KILD_ names are reserved in documents, so they come from here. A
// development copy (devproc.go) gets the real function's.
func (s *Service) WorkloadEnv(envID, resID, depID string, env map[string]string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, err := s.Store.GetDeployment(ctx, depID)
	if err != nil {
		s.Log.Error("a deployment could not be read, so if it is a function its container starts without KILD_FUNCTION_ID and KILD_TRIGGER_TOKEN and its schedules and queues do not work: redeploy it", "resource", resID, "deployment", depID, "err", err)
		return
	}
	snap := deploy.ReadSnapshot(d)
	if snap.Resource == nil || snap.Resource.Kind != domain.KindFunction {
		return
	}
	if isDevCopy(resID, snap.Title) {
		resID = strings.TrimSuffix(resID, devSuffix)
	}
	env["KILD_FUNCTION_ID"] = resID
	env["KILD_TRIGGER_TOKEN"] = s.Token(envID, resID)
}

// explain turns a runner error into what to do.
func explain(runner string, err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument, connect.CodeFailedPrecondition:
		return fmt.Errorf("%w: %v", store.ErrInvalid, msgOf(err))
	case connect.CodeUnavailable:
		return fmt.Errorf("function runner %s is not reachable (%v): check it in Settings → Components", runner, err)
	}
	return fmt.Errorf("function runner %s: %w", runner, err)
}

// deployIsolate is deploy.DeployIsolate.
func (s *Service) deployIsolate(ctx context.Context, d *domain.Deployment, r *domain.Resource, env map[string]string) (string, error) {
	snap := deploy.ReadSnapshot(d)
	runner, err := s.Runner(ctx, nil, nil, r)
	if err != nil {
		return err.Error(), nil
	}
	caps, err := s.Capabilities(ctx, runner)
	if err != nil {
		return sentence(err.Error()) + ". Check it in Settings → Components, then redeploy", nil
	}
	sp := Of(r)
	if err := checkRunner(caps, sp); err != nil {
		return sentence(invalid(err)), nil
	}
	if !caps.GetArtifacts() { // a component has no use for them: the receiver is on this host, where it may not connect
		env = s.telemetryEnv(snap.ProjectID, d.EnvironmentID, d.ResourceID, d.ID, r.Name, sp, env)
	}
	m, path, err := s.manifest(ctx, caps, snap.ProjectID, d.EnvironmentID, runnerID(d), d.ID, r, env)
	if err != nil {
		return sentence(err.Error()), nil
	}
	dep, err := s.deployOn(ctx, runner, m, sp.Artifact, path)
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeResourceExhausted:
			return fmt.Sprintf("The runner %s refused the function: %v", runner, msgOf(err)), nil
		case connect.CodeUnavailable:
			return fmt.Sprintf("The runner %s is not reachable (%v). Check it in Settings → Components, then redeploy", runner, err), nil
		}
		if errors.Is(err, store.ErrInvalid) {
			return sentence(invalid(err)), nil
		}
		return "", err
	}
	if dep != nil {
		s.Logs(d.ResourceID, d.ID, "system", fmt.Sprintf("On %s (%s): %s %s", runner, dep.Runtime, dep.State, dep.Message))
	}
	return "", nil
}

// sentence is msg with a capital first letter.
func sentence(msg string) string {
	r, n := utf8.DecodeRuneInString(msg)
	return string(unicode.ToUpper(r)) + msg[n:]
}

// isolateEgress turns the project's egress policy (D89) into the hosts an
// isolate may reach. An isolate connects from the host itself, so it cannot
// take an egress gateway's path: that fails closed with what to do instead.
// Wildcard names and address ranges cannot be expressed as runtime flags, so
// they are left out (narrower, never wider).
// noEgress as the whole allow-list allows nothing (the runners' isolate.NoEgress).
const noEgress = "-"

func isolateEgress(pol *networkv1.EgressPolicy) ([]string, error) {
	if pol == nil {
		return nil, nil
	}
	if pol.Path != nil {
		return nil, errors.New("this project sends its traffic through an egress gateway, which isolate runners (f/deno, f/workerd) cannot follow: " +
			"pick f/wasm or a process runner (f/source, f/oci) for this function, or remove the egress instance in Project → Egress")
	}
	if !pol.Allowlist {
		return nil, nil
	}
	var out []string
	for _, d := range pol.AllowDomains {
		if !strings.Contains(d, "*") {
			out = append(out, d)
		}
	}
	for _, c := range pol.AllowCidrs {
		if ip, bits, ok := strings.Cut(c, "/"); !ok {
			out = append(out, c)
		} else if (bits == "32" && !strings.Contains(ip, ":")) || bits == "128" {
			out = append(out, ip)
		}
	}
	if len(out) == 0 {
		return []string{noEgress}, nil
	}
	return out, nil
}

// Redeploy puts a serving isolate deployment back on its runner (after the
// runner lost it: a new runner instance, a wiped state directory).
func (s *Service) Redeploy(ctx context.Context, d *domain.Deployment) error {
	snap := deploy.ReadSnapshot(d)
	env, err := s.Engine.RunEnv(ctx, d)
	if err != nil {
		return err
	}
	msg, err := s.deployIsolate(ctx, d, snap.Resource, env)
	if err == nil && msg != "" {
		err = errors.New(msg)
	}
	return err
}

// readLimited reads at most n bytes, failing beyond.
func readLimited(r io.Reader, n int) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, int64(n)+1))
	if err != nil {
		return nil, fmt.Errorf("cut off after %d bytes (%w): the function crashed, ran out of memory or closed the connection while it answered. Its logs say more", len(b), err)
	}
	if len(b) > n {
		return nil, fmt.Errorf("larger than %d bytes (functions.http.max_body)", n)
	}
	return b, nil
}

// msgOf is a runner error's own message, without the connect code prefix.
func msgOf(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}
