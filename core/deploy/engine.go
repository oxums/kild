// Package deploy is Kild's deploy engine (docs/03-architecture.md
// "Deployments"). It moves deployments through
//
//	Queued → Building → Deploying → Active → Draining → Removed
//	  └──────────┴──────────┴─────────┴──► Failed | Crashed | Skipped | Cancelled
//
// driving component instances only through their contracts (builder,
// source, container, network, ingress), so the same code runs on the fakes
// and on the real components; which instance serves a resource is a binding
// or a config entry (deploy.instance.<kind>).
//
// Durability: every step runs as a durable job (core/jobs: leased, retried
// after a crash) and is idempotent, keyed by the deployment id: Apply is
// idempotent per workload id, routes are recomputed from the database as a
// whole snapshot, and the follow-up work of a transition (drain jobs, cron
// firings) is enqueued in the same transaction as the transition itself. A
// killed server therefore converges to the right state when any server
// picks the jobs up again; the supervisor (supervise.go) repairs the rest
// level-triggered: lost workloads, orphans, restart policy, liveness.
//
// Cutover (zero dropped requests): the new deployment must pass its health
// check before it gets traffic. Then it is added to the routes next to the
// old one, the old one keeps serving for the overlap (teardownEnabled +
// drainingSeconds, else deploy.teardown.overlap), is taken out of the routes
// (the router finishes its in-flight requests), and only after the router
// confirmed that and deploy.cutover.settle passed does it get SIGTERM, then
// SIGKILL after the stop grace. This is the Kubernetes endpoint-removal-
// before-SIGTERM ordering and Railway's overlap/draining split.
package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/build"
	"github.com/oxums/kild/core/buildnodes"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/vars"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// Job kinds.
const (
	JobRun     = "deploy.run"     // a deployment's pipeline
	JobDrain   = "deploy.drain"   // stop and remove a replaced deployment
	JobRestart = "deploy.restart" // restart a running deployment's processes
	JobCron    = "deploy.cron"    // one scheduled run of a cron service
	JobMove    = "volume.move"    // a volume and its service to another machine (place_move.go)
)

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

var (
	setPoll = config.NewDuration("deploy.health.poll_interval", 500*time.Millisecond,
		config.Desc("Deploy status poll interval", "How often a deploying or stopping workload's state is read from the backend."),
		config.UnitOf("ms"), config.Range(50, 60_000), config.IsAdvanced())
	setHealthTimeout = config.NewDuration("deploy.health.timeout", 300*time.Second,
		config.Desc("Default health check timeout", "How long a new deployment may take to become healthy when its healthcheckTimeout is not set. A service without a health check shows as Starting for this long while nothing listens on the port it publishes, then as Not answering with what to check."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), scoped)
	setPrepareTimeout = config.NewDuration("deploy.start.prepare_timeout", 30*time.Minute,
		config.Desc("Image preparation timeout", "How long pulling an image and preparing its files may take before a deployment fails. The health check timeout starts once the container runs."),
		config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), scoped)
	setPollFirst = config.NewDuration("deploy.health.poll_first", 50*time.Millisecond,
		config.Desc("First status polls", "Right after something changed on a starting deployment its state is read this often; the reads then get rarer, up to deploy.health.poll_interval. It is what makes a fast start, and a wake, look fast."),
		config.UnitOf("ms"), config.Range(10, 60_000), config.IsAdvanced())
	setProbeInterval = config.NewDuration("deploy.health.probe_interval", 2*time.Second,
		config.Desc("Health probe interval", "How often the backend calls a starting deployment's health check path."),
		config.UnitOf("ms"), config.Range(100, 600_000), scoped, config.IsAdvanced())
	setProbeTimeout = config.NewDuration("deploy.health.probe_timeout", 5*time.Second,
		config.Desc("Health probe timeout", "How long one health check call may take before it counts as failed."),
		config.UnitOf("ms"), config.Range(100, 600_000), scoped, config.IsAdvanced())
	setOverlap = config.NewDuration("deploy.teardown.overlap", 0,
		config.Desc("Default overlap", "How long the old deployment keeps serving next to the new one when the service's teardown setting is off."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), scoped)
	setSettle = config.NewDuration("deploy.cutover.settle", time.Second,
		config.Desc("Cutover settle time", "After an old deployment is taken out of the routes, how long to wait before sending it SIGTERM, so requests already on their way still reach it."),
		config.UnitOf("ms"), config.Range(0, 600_000), scoped)
	setStopGrace = config.NewDuration("deploy.stop.grace", 10*time.Second,
		config.Desc("Stop grace period", "Time between SIGTERM and SIGKILL when a deployment is stopped."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), scoped)
	setRetryInterval = config.NewDuration("deploy.component.retry_interval", 5*time.Second,
		config.Desc("Unavailable component: retry interval", "How often a deployment step retries a component that answers \"unavailable\" (restarting, or a builder whose BuildKit is starting)."),
		config.UnitOf("ms"), config.Range(100, 600_000), scoped, config.IsAdvanced())
	setRetryBudget = config.NewDuration("deploy.component.retry_budget", 2*time.Minute,
		config.Desc("Unavailable component: retry budget", "How long a deployment step keeps retrying an unavailable component before the deployment fails with the component's last error."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), scoped)
	setBuildTimeout = config.NewDuration("deploy.build.timeout", 30*time.Minute,
		config.Desc("Build timeout", "A build running longer than this fails."), config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), scoped)
	setImageRepo = config.NewString("deploy.build.image_repository", "",
		config.Desc("Built image repository", "Where builders push images: <repository>/<project>/<service>:<deployment>. "+
			"Empty: the embedded registry (registry.listen)/kild, which this node's builder and container backend both reach."), config.IsAdvanced())
	setDefaultPort = config.NewInt("deploy.service.default_port", 8080,
		config.Desc("Default HTTP port", "The port a service is expected to listen on (and gets as PORT) when it sets none and has no domain with a port."),
		config.Range(1, 65535), scoped)
	setRailwayAliases = config.NewBool("vars.railway_aliases", true,
		config.Desc("Railway variable names", "Also set RAILWAY_* names next to the KILD_* variables, so Railway apps and templates run unchanged."),
		config.In(config.ScopeWorkspace, config.ScopeProject))
	setSkipLookback = config.NewInt("deploy.build.skip_lookback", 50,
		config.Desc("Skipped builds: deployments searched", "With skipBuilds on, how many of the service's recent deployments are searched for an image of the same commit."),
		config.Range(1, 1000), config.IsAdvanced())
)

// DefaultPort is deploy.service.default_port for an environment.
func DefaultPort(cfg *config.Resolver, projectID, envID string) int {
	return setDefaultPort.Get(cfg, (&Engine{}).chain(projectID, envID))
}

// RailwayAliases is vars.railway_aliases for a project.
func RailwayAliases(cfg *config.Resolver, projectID string) bool {
	return setRailwayAliases.Get(cfg, (&Engine{}).chain(projectID, ""))
}

// Options wire an Engine.
type Options struct {
	Store      store.Store
	Config     *config.Resolver
	Jobs       *jobs.Runner // handlers are registered here; nil: deployments stay queued
	Components Components
	// Logs receives deployment log lines (streams build, system, stdout, stderr).
	Logs func(resourceID, deploymentID, stream string, lines ...string)
	// Events returns the events to emit with a deployment's state change
	// (inside its transaction): the API's resource.status and deployment view.
	Events  func(ctx context.Context, tx store.Tx, kind string, d *domain.Deployment) ([]domain.Event, error)
	Version string
	Logger  *slog.Logger
	// Hook, when set, runs before every step with its name; an error aborts
	// the step as a crash would. Tests use it to kill the engine mid-deploy.
	Hook func(ctx context.Context, step, deploymentID string) error
	// Admit, when set, checks a deployment at admission (quotas, component
	// grants: core/quota, core/teams); its error fails the deployment with that message.
	Admit func(ctx context.Context, tx store.Tx, req Request, bindings map[string]string) error
	// Pull, when set, receives a starting deployment's image pull progress
	// (pull.go) to publish live; called from the deploy step, keep it quick.
	Pull func(envID string, p PullState)
	// Redact, when set, masks secrets in a workload's output before it is
	// quoted in a deployment's message (the log lines are masked by Logs).
	Redact func(resourceID, text string) string
	// ReadLog, when set, has the log collector read what a workload that exited printed,
	// to its end or until ctx ends: the engine is about to delete it, and its output with
	// it. instance and handle are those of the machine it ran on.
	ReadLog func(ctx context.Context, instance, handle string, w *containerv1.Workload)
	// Fleet is where services run once there are other machines (D356); nil: only here.
	Fleet *Fleet
	// Isolator builds in microVMs (builder.isolation, D359).
	Isolator *build.Isolator
	// Limiter holds builds to builder.limits.* (D393). nil: it cannot, and a
	// build with a limit fails and says so.
	Limiter *build.Limiter
	// Builders has other machines build (build_nodes.go, D412). nil: only this one does.
	Builders *buildnodes.Manager
	// Untrusted, when set, says whether an environment runs code nobody on the
	// team wrote (a fork's preview). Its error keeps the build from running.
	Untrusted func(ctx context.Context, ops store.Ops, envID string) (bool, error)
	// Logins, when set, gives builds the registry logins of their project (logins.go).
	Logins Logins
	// LookupHost resolves the names of public ports (portnames.go); nil: the system's resolver.
	LookupHost func(ctx context.Context, host string) ([]string, error)
	// ImageArchs, when set, asks an image's registry which processors it has builds for (GOARCH names).
	ImageArchs func(ctx context.Context, projectID, ref string) ([]string, error)
	// ImageLayers, when set, lists the layers of an image in Kild's own registry.
	ImageLayers func(ctx context.Context, ref string) ([]string, error)
}

// Engine is the deploy engine. Build with New, call Start and Stop.
type Engine struct {
	st      store.Store
	cfg     *config.Resolver
	jobs    *jobs.Runner
	comps   Components
	logs    func(resID, depID, stream string, lines ...string)
	events  func(ctx context.Context, tx store.Tx, kind string, d *domain.Deployment) ([]domain.Event, error)
	version string
	log     *slog.Logger
	hook    func(ctx context.Context, step, deploymentID string) error
	admit   func(ctx context.Context, tx store.Tx, req Request, bindings map[string]string) error
	gate    GateFunc // "may this deploy start now" (core/gates); nil: always (deps_gate.go)
	// imageGate is asked again once the image is known (core/scan, scan_seam.go).
	imageGate GateFunc

	mu         sync.Mutex
	running    map[string]context.CancelCauseFunc // deployment id → cancel of the step running here
	restarting map[string]int                     // resource id → restarts in flight
	backoff    map[string]time.Time               // workload id → earliest next restart
	ends       map[string]ends                    // workload id → told to stop by the supervisor (supervise.go)
	refused    map[string]string                  // workload id → why its backend refused to start it (supervise.go)
	pulls      map[string]*pullTracker            // deployment id → its image pull (pull.go)
	onPull     func(envID string, p PullState)
	redact     func(resourceID, text string) string
	readLog    func(ctx context.Context, instance, handle string, w *containerv1.Workload)

	egress      egressApply // changed egress policies of running services (egress_apply.go)
	routes      routeSync
	lb          lbState     // replicas out of rotation (lb.go)
	listen      listenState // whether apps answer on the ports they publish (listen.go)
	names       nameCheck   // where the names of public ports lead (portnames.go)
	lookupHost  func(ctx context.Context, host string) ([]string, error)
	sleep       sleepState // scale to zero (sleep.go)
	press       press      // the host's memory (memory_ladder.go)
	pressesMu   sync.Mutex
	presses     map[string]*press // the nodes'
	awake       listed
	forwards    forwards     // listeners into clusters (foreign.go)
	pub         publishState // publishers' bases and function rule hosts (publish.go)
	rel         relState     // blue-green and canary releases (release_machine.go)
	fleet       *Fleet       // other machines (place_fleet.go); nil: none
	pl          placeState   // what was placed lately (place.go)
	gpus        gpuState     // which GPUs there are (gpu.go)
	isolator    *build.Isolator
	limiter     *build.Limiter
	builders    *buildnodes.Manager
	untrusted   func(ctx context.Context, ops store.Ops, envID string) (bool, error)
	logins      Logins
	imageArchs  func(ctx context.Context, projectID, ref string) ([]string, error)
	imageLayers func(ctx context.Context, ref string) ([]string, error)
	placeNotify func(ctx context.Context, d *domain.Deployment, projectID, title, body string, bad bool)
	routers     NodeRouters // routers on other machines (place_routes.go); nil: none
	nodeRoutes  nodeRoutes
	vmPass      sync.Mutex // held by the pass over the virtual machines (vm_seam.go)
	vmSwept     time.Time  // its last sweepVMs
	vmWork      sync.Map   // what the pass still works on, by deployment or handle
	vmStarting  atomic.Int32
	vmOff       sync.Map        // when a machine was first seen off, by deployment
	vmUnknown   sync.Map        // handles that were told to be another Kild's
	travel      travelSeam      // time travel (travel_seam.go)
	ctx         context.Context // ends with Stop; a wake outlives the request that started it
	stop        context.CancelFunc
	wg          sync.WaitGroup
}

// New builds the engine and registers its job handlers.
func New(o Options) *Engine {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Logs == nil {
		o.Logs = func(string, string, string, ...string) {}
	}
	e := &Engine{st: o.Store, cfg: o.Config, jobs: o.Jobs, comps: o.Components, logs: o.Logs, events: o.Events, version: o.Version,
		log: o.Logger.With("area", "deploy"), hook: o.Hook, admit: o.Admit, onPull: o.Pull, redact: o.Redact, readLog: o.ReadLog, fleet: o.Fleet, isolator: o.Isolator, limiter: o.Limiter, builders: o.Builders, untrusted: o.Untrusted, logins: o.Logins, lookupHost: o.LookupHost, imageArchs: o.ImageArchs, imageLayers: o.ImageLayers,
		running: map[string]context.CancelCauseFunc{}, restarting: map[string]int{}, backoff: map[string]time.Time{}, ends: map[string]ends{}, refused: map[string]string{}}
	if e.lookupHost == nil {
		e.lookupHost = net.DefaultResolver.LookupHost
	}
	e.routes.kick = make(chan struct{}, 1)
	// Every deployment created or moved resyncs the routes (coalesced): the
	// building page follows queued → building → deploying (routes.go).
	o.Store.AfterCommit(func(c store.Commit) {
		for _, ev := range c.Events {
			if ev.Kind == "deployment.created" || ev.Kind == "deployment.state" {
				e.routes.request()
				return
			}
		}
	})
	if e.jobs != nil {
		e.jobs.Handle(JobRun, e.runJob)
		e.jobs.Handle(JobDrain, e.drainJob)
		e.jobs.Handle(JobRestart, e.restartJob)
		e.jobs.Handle(JobCron, e.cronJob)
		e.jobs.Handle(JobDependents, e.dependentsJob)
		e.jobs.Handle(JobReleaseTick, e.releaseTickJob)
		e.jobs.Handle(JobMove, e.moveJob)
	}
	return e
}

// Start runs the supervisor and the route sync loop.
func (e *Engine) Start(ctx context.Context) {
	ctx, e.stop = context.WithCancel(ctx)
	e.ctx = ctx
	if e.fleet != nil {
		if err := e.fleet.Book.Load(ctx); err != nil { // tried again by every supervisor pass; nothing starts until then
			e.log.Error("reading which machine runs what", "err", err)
		}
	}
	e.egress.policy = EgressPolicy
	e.startActivator()
	e.loadReleases(ctx)
	e.loadRestarts(ctx)
	if err := e.loadFrozen(ctx); err != nil { // tried again by its loop
		e.log.Error("reading which services are paused while they sleep", "err", err)
	}
	e.wg.Add(4)
	go func() { defer e.wg.Done(); e.frozenLoop(ctx) }()
	go func() { defer e.wg.Done(); e.superviseLoop(ctx) }()
	go func() { defer e.wg.Done(); e.routeLoop(ctx) }()
	go func() { defer e.wg.Done(); e.idleLoop(ctx) }()
	if e.isolator != nil {
		e.wg.Add(1)
		go func() { defer e.wg.Done(); e.isolator.Run(ctx) }()
	}
}

// Stop ends the background loops (jobs stop with their runner).
func (e *Engine) Stop() {
	if e.stop != nil {
		e.stop()
	}
	e.wg.Wait()
	if e.sleep.act != nil {
		e.nodeRoutes.relay.set(nil)
		e.sleep.act.Close()
		e.idleForwards(0)
	}
}

func (e *Engine) chain(projectID, envID string) config.Chain {
	c := config.Chain{{Scope: config.ScopeInstance}}
	if projectID != "" {
		c = append(c, config.Ref{Scope: config.ScopeProject, ID: projectID})
	}
	if envID != "" {
		c = append(c, config.Ref{Scope: config.ScopeEnvironment, ID: envID})
	}
	return c
}

func (e *Engine) healthTimeout(snap *Snapshot) time.Duration {
	if t := specOf(snap.Resource).Config.HealthcheckTimeout; t > 0 {
		return e.stretch(snap, seconds(t))
	}
	if t := plannedStart(specOf(snap.Resource).Config.DockerfileInline); t > 0 {
		return e.stretch(snap, t)
	}
	return e.stretch(snap, setHealthTimeout.Get(e.cfg, e.chain(snap.ProjectID, "")))
}

func (e *Engine) prepareTimeout(snap *Snapshot) time.Duration {
	return setPrepareTimeout.Get(e.cfg, e.chain(snap.ProjectID, ""))
}

func (e *Engine) stopGrace(d *domain.Deployment, snap *Snapshot) time.Duration {
	return setStopGrace.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
}

// overlap is how long a replaced deployment keeps serving next to its successor.
func (e *Engine) overlap(snap *Snapshot, envID string) time.Duration {
	if isVM(snap) {
		return 0 // both are the same machine
	}
	if cfg := specOf(snap.Resource).Config; cfg.TeardownEnabled {
		return seconds(cfg.DrainingSeconds)
	}
	return setOverlap.Get(e.cfg, e.chain(snap.ProjectID, envID))
}

// ---- creating deployments ----

// Request asks for a deployment of one resource of a revision.
type Request struct {
	Project  *domain.Project
	Env      *domain.Environment
	Doc      *domain.Document // the revision's document: variables resolve against it
	Revision int64
	Resource string // resource id
	Title    string
	// Deleted is what the same change deleted, by name. That stopped when the
	// change was applied, before this deployment began to start.
	Deleted []string
	// Source details when a push triggered it.
	CommitSha, CommitMessage, Author, Branch string
	PRNumber                                 string
	// Repo overrides the resource's repository for this deployment: a g/upload name (kild up).
	Repo string
	// Image overrides the resource's image for this deployment: a digest-pinned
	// ref such as nginx:latest@sha256:… from image auto-update (core/autoupdate).
	Image string
	// Trigger is what started it (TriggerManual, TriggerPush…; empty: manual).
	Trigger string
	// Reuse runs the image this deployment runs, with its commit, instead of
	// building or pulling: changes that need only new processes (D74).
	// Ignored when it never got an image.
	Reuse *domain.Deployment
	// NoCache builds without what is in the build cache. The service then goes on
	// with a cache of its own (owncache.go).
	NoCache bool
	// BuildOn is the machine that builds it, whatever its build list says. nil: the list does.
	BuildOn *BuildOn
	// ClearCache deletes what only this service has in that machine's build cache, after the build.
	ClearCache bool
}

// Build says that somebody wants an image built, also when there is one of the same commit.
func (r *Request) Build() bool { return r.NoCache || r.BuildOn != nil || r.ClearCache }

// Create stores a queued deployment, freezes its snapshot (resolved
// variables, bindings, volumes) and enqueues its pipeline, inside tx.
func (e *Engine) Create(ctx context.Context, tx store.Tx, req Request) (*domain.Deployment, error) {
	r := domain.HARunning(req.Doc).Resources[req.Resource]
	if r == nil {
		return nil, fmt.Errorf("resource %s: %w", req.Resource, store.ErrNotFound)
	}
	sp := specOf(r)
	snap := &Snapshot{Resource: r, Units1024: true, Title: req.Title, Deleted: req.Deleted, ProjectID: req.Env.ProjectID, CommitSha: req.CommitSha,
		Hostname: domain.NetworkName(req.Doc, req.Resource), Image: firstOf(req.Image, sp.Source.Image), Trigger: triggerOf(ctx, req), BuildOn: req.BuildOn, ClearCache: req.ClearCache}
	if repo := firstOf(req.Repo, sp.Source.Repo); repo != "" {
		snap.Repo = strings.TrimPrefix(strings.TrimPrefix(repo, "https://"), "http://")
		if req.Repo == "" {
			snap.RepoURL = "https://" + snap.Repo
		}
		owner, name := gitOf(snap.Repo)
		snap.Git = vars.Git{CommitSHA: req.CommitSha, CommitMessage: req.CommitMessage, Author: req.Author,
			Branch: firstOf(req.Branch, sp.Source.Branch), RepoOwner: owner, RepoName: name, PRNumber: req.PRNumber}
		snap.Image = "" // built from the repository
	}
	reused, digest := false, ""
	if req.Reuse != nil {
		old := ReadSnapshot(req.Reuse)
		if img := firstOf(req.Reuse.ImageDigest, old.Image); img != "" {
			snap.Image, snap.CommitSha, snap.Git, snap.Repo, snap.RepoURL = img, old.CommitSha, old.Git, old.Repo, old.RepoURL
			reused, digest = true, req.Reuse.ImageDigest // kept on the row so image retention protects it (ProtectedImages)
			if req.Trigger == TriggerRotation {
				snap.SameAs = req.Reuse.ID
			}
		}
		staticReuse(snap, req.Reuse) // a static site's settings change serves the same files (static_seam.go)
	}
	defPort := setDefaultPort.Get(e.cfg, e.chain(req.Env.ProjectID, req.Env.ID))
	snap.Port = vars.HTTPPort(r, defPort)
	snap.Architecture = e.Architecture(r, req.Env.ProjectID, req.Env.ID) // frozen with the deployment (arch.go, D91)
	snap.Emulated = snap.Architecture != runtime.GOARCH
	for _, va := range r.Volumes {
		m := Mount{VolumeID: va.Volume, Name: va.Volume, MountPath: va.MountPath, ReadOnly: va.ReadOnly}
		if vr := req.Doc.Resources[va.Volume]; vr != nil {
			m.Name, m.SizeBytes = vr.Name, specOf(vr).Config.SizeBytes
			if g, ok := req.Doc.VolumeGroups[vr.VolumeGroup]; ok && vr.VolumeGroup != "" {
				m.GroupID, m.GroupMaxBytes = vr.VolumeGroup, g.MaxBytes
			}
		}
		snap.Volumes = append(snap.Volumes, m)
	}
	b, err := e.bindings(ctx, e.chain(req.Env.ProjectID, req.Env.ID), req.Doc, r)
	if err != nil {
		return nil, err
	}
	snap.Bindings = b
	if len(snap.Volumes) > 0 {
		if snap.Chosen, err = e.chosen(ctx, e.chain(req.Env.ProjectID, req.Env.ID), req.Doc, r); err != nil {
			return nil, err
		}
	}
	id := domain.NewID(domain.PrefixDeployment)
	if err := e.freezeVariables(ctx, tx, req, id, snap, defPort); err != nil {
		snap.Error = err.Error()
	}
	if e.admit != nil && snap.Error == "" {
		if err := e.admit(ctx, tx, req, b); err != nil {
			snap.Error = err.Error()
		}
	}
	if req.NoCache {
		if snap.NoCache, err = e.IgnoreCache(ctx, tx, req.Env.ID, req.Resource, store.Actor(ctx), false); err != nil {
			return nil, err
		}
	}
	d, err := e.insert(ctx, tx, req.Env.ID, req.Resource, id, req.Revision, snap, "", digest)
	if err == nil {
		err = e.sayUnits(ctx, tx, d, snap)
	}
	if err == nil && reused {
		e.logs(d.ResourceID, d.ID, "build", "No build or pull: only settings that need new processes changed, so it starts "+snap.Image+" again (the image of "+req.Reuse.ID+")")
	}
	return d, err
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// freezeVariables resolves the resource's variables now and stores them on
// the snapshot; anything derived from a sealed value is sealed again.
func (e *Engine) freezeVariables(ctx context.Context, tx store.Tx, req Request, depID string, snap *Snapshot, defPort int) error {
	pr := req.Project
	if pr == nil {
		var err error
		if pr, err = tx.GetProject(ctx, req.Env.ProjectID); err != nil {
			return err
		}
	}
	hosts := domain.EffectiveHostnames(req.Doc)
	tcpHost := config.UIDomainsTCPHost.Get(e.cfg, e.chain(pr.ID, req.Env.ID))
	platform := func(id string) map[string]string {
		r := req.Doc.Resources[id]
		if r == nil {
			return nil
		}
		p := vars.Platform{Project: pr, Env: req.Env, ResourceID: id, Resource: r, Host: hosts[id], Version: e.version, DefaultPort: defPort, TCPHost: tcpHost, PublicHost: config.PublicHost(e.cfg), Via: e.carrierHost}
		if id == req.Resource {
			p.DeploymentID, p.Git = depID, snap.Git
			for _, m := range snap.Volumes {
				p.Volumes = append(p.Volumes, vars.Volume{Name: m.Name, MountPath: m.MountPath})
			}
		}
		own := id == req.Resource && !snap.Foreign && !isolate(snap)
		if own {
			p.Node = vars.Mark(vars.MarkNode, "")
		}
		out := map[string]string{}
		for _, v := range vars.PlatformVars(p) {
			out[v.Name] = v.Value
		}
		if v := out["KILD_PRIVATE_DOMAIN"]; own && v != "" && placement.PlacesOf(r).Chosen() { // each replica's own name (replicas.go)
			out["KILD_PRIVATE_DOMAIN"] = vars.Mark(vars.MarkDomain, v)
			for o, h := range hosts {
				if n, ok := strings.CutPrefix(h, hosts[id]+"-"); ok && o != id && allDigits(n) {
					snap.Named = append(snap.Named, h)
				}
			}
			slices.Sort(snap.Named)
			snap.Named = slices.Compact(snap.Named)
		}
		return out
	}
	in := vars.Input{Doc: req.Doc, ResourceID: req.Resource, Platform: platform,
		Open:           vars.NewOpener(e.st.Sealer(), tx, req.Env.ID),
		RailwayAliases: setRailwayAliases.Get(e.cfg, e.chain(pr.ID, ""))}
	if CompatBroken != nil {
		in.Broken = func(id string) string { return CompatBroken(pr.ID, req.Env.ID, id, req.Doc.Resources[id]) }
	}
	res, err := vars.Resolve(ctx, in)
	if err != nil {
		return err
	}
	snap.Warnings = res.Warnings
	if err := e.freezeFiles(ctx, tx, in, res, pr.ID, req.Env.ID, snap); err != nil {
		return err
	}
	for k, v := range res.Build { // there is one image for all replicas
		res.Build[k] = vars.Generic(v)
	}
	split := func(in map[string]string) (plain, sealed map[string]string, err error) {
		plain, sealed = map[string]string{}, map[string]string{}
		for k, v := range in {
			if !res.Secret[k] {
				plain[k] = v
				continue
			}
			if sealed[k], err = vars.Seal(ctx, e.st.Sealer(), tx, pr.ID, req.Env.ID, "deploy."+req.Resource, k, v); err != nil {
				return nil, nil, err
			}
		}
		return plain, sealed, nil
	}
	if snap.Env, snap.SecretEnv, err = split(res.Run); err != nil {
		return err
	}
	snap.BuildArgs, snap.BuildSecrets, err = split(res.Build)
	return err
}

// openEnv returns the run (or build) environment with sealed values opened, as it is for every replica.
func (e *Engine) openEnv(ctx context.Context, d *domain.Deployment, plain, sealed map[string]string) (map[string]string, error) {
	out, err := e.openMarked(ctx, d, plain, sealed)
	return fillEnv(out, func(string) string { return "" }), err
}

// openMarked is openEnv with the places that differ per replica, for who starts one (replicaEnv).
func (e *Engine) openMarked(ctx context.Context, d *domain.Deployment, plain, sealed map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(plain)+len(sealed))
	for k, v := range plain {
		out[k] = v
	}
	open := vars.NewOpener(e.st.Sealer(), e.st, d.EnvironmentID)
	for k, v := range sealed {
		pt, err := open(ctx, "deploy."+d.ResourceID, k, v)
		if err != nil {
			return nil, err
		}
		out[k] = pt
	}
	renew, err := e.renewer(ctx, d)
	if err != nil {
		return nil, err
	}
	if renew != nil {
		for k, v := range out {
			out[k] = renew(v)
		}
	}
	return out, nil
}

// Rollback deploys an earlier deployment's snapshot again: same variables,
// same image, no rebuild. Only deployments that produced an image qualify.
func (e *Engine) Rollback(ctx context.Context, tx store.Tx, target *domain.Deployment, title string) (*domain.Deployment, error) {
	snap := ReadSnapshot(target)
	if snap.Resource == nil {
		return nil, fmt.Errorf("%w: deployment %s has no snapshot to roll back to", store.ErrInvalid, target.ID)
	}
	if img := firstOf(target.ImageDigest, snap.Image); img != "" {
		snap.Image = img
	} else if err := staticRollbackCheck(&snap, target); err != nil {
		return nil, err
	} else if !isolate(&snap) || fetchPlan(&snap) != nil { // an isolate function's snapshot holds its code (once fetched): no image needed
		return nil, fmt.Errorf("%w: deployment %s never produced an image (it is %s), so there is nothing to roll back to; pick a deployment that went live",
			store.ErrInvalid, target.ID, target.State)
	}
	if err := e.oldData(ctx, tx, target); err != nil { // travel_seam.go
		return nil, err
	}
	snap.Title, snap.Error, snap.Trigger, snap.Deleted = title, "", TriggerRollback, nil
	snap.BuildOn, snap.ClearCache = nil, false // they were for that one build
	return e.insert(ctx, tx, target.EnvironmentID, target.ResourceID, domain.NewID(domain.PrefixDeployment), target.Revision, &snap, target.ID, "")
}

func (e *Engine) insert(ctx context.Context, tx store.Tx, envID, resID, id string, revision int64, snap *Snapshot, rollbackOf, digest string) (*domain.Deployment, error) {
	if err := e.mayCreate(ctx, tx, envID, resID, snap); err != nil { // travel_seam.go
		return nil, err
	}
	snap.TriggeredByName, snap.Node, snap.NodeName, snap.BuiltOn, snap.BuildWhy = "", "", "", nil, nil // a rollback's are those of the old one
	if actor := store.Actor(ctx); strings.HasPrefix(actor, domain.PrefixUser+"_") {
		if us, err := tx.GetUsers(ctx, []string{actor}); err == nil && us[actor] != nil {
			snap.TriggeredByName = firstOf(us[actor].Name, us[actor].Email)
		}
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	d := &domain.Deployment{ID: id, EnvironmentID: envID, ResourceID: resID, Revision: revision, State: domain.DeployQueued,
		Snapshot: raw, TriggeredBy: store.Actor(ctx), RollbackOf: rollbackOf, Message: "Queued", ImageDigest: digest}
	if err := tx.CreateDeployment(ctx, d); err != nil {
		return nil, err
	}
	if _, err := jobs.Enqueue(ctx, tx, e.cfg, JobRun, jobArgs{DeploymentID: d.ID}, jobs.UniqueKey("deploy:"+d.ID)); err != nil {
		return nil, err
	}
	evs, err := e.eventsFor(ctx, tx, "deployment.created", d)
	if err != nil {
		return nil, err
	}
	what := "Deploy"
	if rollbackOf != "" {
		what = "Rollback"
	}
	evs = append(evs, activity.Event(ctx, snap.ProjectID, activity.Entry{Kind: activity.DeployStarted, EnvironmentID: envID, ResourceID: resID,
		DeploymentID: d.ID, Revision: revision, Text: fmt.Sprintf("%s of %s started: %s", what, resName(snap), snap.Title)}))
	return d, tx.Emit(evs...)
}

func resName(s *Snapshot) string {
	if s.Resource != nil && s.Resource.Name != "" {
		return s.Resource.Name
	}
	return "the service"
}

func (e *Engine) eventsFor(ctx context.Context, tx store.Tx, kind string, d *domain.Deployment) ([]domain.Event, error) {
	if e.events == nil {
		return nil, nil
	}
	return e.events(ctx, tx, kind, d)
}

// Teardown stops a deleted resource, inside tx: unfinished deployments are
// cancelled, running ones drain at once.
func (e *Engine) Teardown(ctx context.Context, tx store.Tx, envID, resID string) error {
	if err := e.releaseEndTx(ctx, tx, envID, resID, "the service was deleted"); err != nil {
		return err
	}
	list, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, Unfinished: true}, store.Page{Limit: 1000})
	if err != nil {
		return err
	}
	for _, d := range list.Items {
		switch d.State {
		case domain.DeployActive, domain.DeploySleeping, domain.DeployPaused:
			if err := e.retire(ctx, tx, d, 0, "Removed with its resource"); err != nil {
				return err
			}
		case domain.DeployDraining: // it ends by itself, or stopOld has it rest
		default:
			if _, err := e.transitionTx(ctx, tx, d, domain.DeployCancelled, d.Step, "Cancelled: the resource was deleted"); err != nil && !errors.Is(err, store.ErrConflict) {
				return err
			}
			e.cancelLocal(d.ID, errCancelled)
		}
	}
	if err := e.stopOld(ctx, tx, envID, resID, list.Items); err != nil {
		return err
	}
	e.routes.request()
	if err := tx.DeleteRecord(ctx, recordWakes, resID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err := tx.DeleteRecord(ctx, recordReplicas, inEnv(envID, resID)); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// retire moves a serving deployment to Draining and schedules its stop after overlap (inside tx).
func (e *Engine) retire(ctx context.Context, tx store.Tx, d *domain.Deployment, overlap time.Duration, msg string) error {
	if snap := ReadSnapshot(d); d.State != domain.DeployActive || isolate(&snap) && e.keepable(&snap) {
		overlap = 0 // it is asleep or paused, or its runner has put the new version in its place: nothing of it serves
	}
	if _, err := e.transitionTx(ctx, tx, d, domain.DeployDraining, stepOverlap, msg); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil
		}
		return err
	}
	return e.enqueueDrain(ctx, tx, d.ID, overlap)
}

// Abort cancels a deployment that has not gone live. An update that has taken
// over nodes already goes back over them first, and is cancelled after that.
func (e *Engine) Abort(ctx context.Context, d *domain.Deployment, by string) (*domain.Deployment, error) {
	defer e.lockUpdate(d)()                                 // no replica takes over a node in between
	if ok, err := e.backOut(ctx, d, by); ok || err != nil { // place_nodes.go
		return d, err
	}
	out, err := e.transition(ctx, d, domain.DeployCancelled, d.Step, "Cancelled by "+by)
	if err != nil {
		return nil, err
	}
	e.cancelLocal(d.ID, errCancelled)
	e.logs(d.ResourceID, d.ID, "system", "Deployment cancelled by "+by)
	return out, nil
}

// Restart restarts a running deployment's processes (same deployment, fresh process), inside tx.
func (e *Engine) Restart(ctx context.Context, tx store.Tx, d *domain.Deployment) error {
	if err := e.travelling(ctx, tx, d.EnvironmentID, d.ResourceID); err != nil { // travel_seam.go
		return err
	}
	j, err := jobs.Enqueue(ctx, tx, e.cfg, JobRestart, jobArgs{DeploymentID: d.ID}, jobs.UniqueKey("restart:"+d.ID))
	if err == nil && j.State == domain.JobPending { // else one just ends, which would never clear it
		e.askedRestart(d.ResourceID, true) // shown at once; the job clears it
	}
	return err
}

// NotRestarted is for who called Restart when its tx did not go through: no job comes to clear what it noted.
func (e *Engine) NotRestarted(resID string) { e.askedRestart(resID, false) }

// askedRestart notes that a restart job waits for a resource. However often it
// was asked for, there is one job.
func (e *Engine) askedRestart(resID string, is bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if is {
		e.restarting["asked/"+resID] = 1
	} else {
		delete(e.restarting, "asked/"+resID)
	}
}

// loadRestarts finds the restarts that were under way when Kild stopped. Until
// their job goes on, a replica that ended was told to, and has not crashed.
func (e *Engine) loadRestarts(ctx context.Context) {
	list, err := e.st.ListJobs(ctx, store.JobFilter{Kinds: []string{JobRestart}, States: []domain.JobState{domain.JobPending, domain.JobRunning}}, store.Page{Limit: 500})
	if err != nil {
		e.log.Warn("load restarts", "err", err)
		return
	}
	for _, j := range list.Items {
		if a, err := parseArgs(j); err == nil {
			if d, err := e.st.GetDeployment(ctx, a.DeploymentID); err == nil {
				e.askedRestart(d.ResourceID, true)
				if now, err := e.st.GetJob(ctx, j.ID); err != nil || now.State != domain.JobPending && now.State != domain.JobRunning { // it was faster
					e.askedRestart(d.ResourceID, false)
				}
			}
		}
	}
}

// Restarting reports whether a resource is restarting now, or is about to.
func (e *Engine) Restarting(resID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restarting[resID] > 0 || e.restarting["asked/"+resID] > 0
}

func (e *Engine) markRestarting(resID string, n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.restarting[resID] += n; e.restarting[resID] <= 0 {
		delete(e.restarting, resID)
	}
}

var errCancelled = errors.New("deployment cancelled")

func (e *Engine) cancelLocal(depID string, cause error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c := e.running[depID]; c != nil {
		c(cause)
	}
}

// ---- transitions ----

const (
	stepOverlap  = "overlap"  // Draining, still in the routes
	stepStopping = "stopping" // Draining, out of the routes, being stopped
)

func (e *Engine) transitionTx(ctx context.Context, tx store.Tx, d *domain.Deployment, to domain.DeploymentState, step, msg string) (*domain.Deployment, error) {
	out, err := tx.TransitionDeployment(ctx, d.ID, d.State, to, step, msg)
	if err != nil {
		return nil, err
	}
	evs, err := e.eventsFor(ctx, tx, "deployment.updated", out)
	if err != nil {
		return nil, err
	}
	snap := ReadSnapshot(out)
	if a, ok := outcome(out, &snap); ok && (d.State != domain.DeploySleeping || to != domain.DeployActive) { // waking up is no deploy
		if d.State == domain.DeployPaused && to == domain.DeployActive {
			a.Kind, a.Text, a.ActorID = activity.DeployResumed, "Resumed "+resName(&snap), ""
			if isVM(&snap) {
				a.Text = "Started " + resName(&snap)
			}
		}
		evs = append(evs, activity.Event(ctx, snap.ProjectID, a))
	}
	if to == domain.DeployActive { // dependents its failure had stopped redeploy now (deps_gate.go)
		if _, err := jobs.Enqueue(ctx, tx, e.cfg, JobDependents, jobArgs{DeploymentID: out.ID}, jobs.UniqueKey("dependents:"+out.ID)); err != nil {
			return nil, err
		}
	}
	return out, tx.Emit(evs...)
}

// outcome is the activity entry of a state a deployment just reached.
func outcome(d *domain.Deployment, snap *Snapshot) (activity.Entry, bool) {
	a := activity.Entry{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, DeploymentID: d.ID, Revision: d.Revision, ActorID: d.TriggeredBy}
	name := resName(snap)
	switch d.State {
	case domain.DeployActive:
		a.Kind, a.Text = activity.DeploySucceeded, fmt.Sprintf("Deployed %s: %s", name, snap.Title)
	case domain.DeployFailed:
		a.Kind, a.Text, a.Message = activity.DeployFailed, fmt.Sprintf("Deploy of %s failed", name), d.Message
	case domain.DeployCrashed:
		a.Kind, a.Text, a.Message, a.ActorID = activity.DeployCrashed, fmt.Sprintf("%s crashed", name), d.Message, "system"
	case domain.DeployCancelled:
		a.Kind, a.Text, a.Message, a.ActorID = activity.DeployCancelled, fmt.Sprintf("Deploy of %s cancelled", name), d.Message, ""
	case domain.DeployPaused:
		a.Kind, a.Text, a.Message, a.ActorID = activity.DeployPaused, "Paused "+name, d.Message, ""
		if isVM(snap) {
			a.Text = name + " is off"
		}
	default:
		return a, false
	}
	return a, true
}

func (e *Engine) transition(ctx context.Context, d *domain.Deployment, to domain.DeploymentState, step, msg string) (*domain.Deployment, error) {
	var out *domain.Deployment
	err := e.st.Tx(ctx, func(tx store.Tx) error {
		var err error
		out, err = e.transitionTx(ctx, tx, d, to, step, msg)
		return err
	})
	if err == nil && (to == domain.DeployActive || to.Terminal() || to == domain.DeployDraining || to == domain.DeployPaused) {
		e.routes.request()
	}
	return out, err
}

// fail ends a deployment with a reason, logged as the last line.
func (e *Engine) fail(ctx context.Context, d *domain.Deployment, to domain.DeploymentState, msg string) (*domain.Deployment, error) {
	return e.failOn(ctx, d, "", to, msg)
}

// failOn is fail when it is known which machine it failed on. "": where all of
// it was, if that is one machine. Its replicas lose their places next, and why
// it failed may have to be looked for on that machine (D399).
func (e *Engine) failOn(ctx context.Context, d *domain.Deployment, node string, to domain.DeploymentState, msg string) (*domain.Deployment, error) {
	if !e.fleet.On() {
		node = placement.Server // written down too: later there may be more machines
	} else if node == "" {
		switch all := e.nodesOf(d.ID); len(all) {
		case 0:
			node = placement.Server // it had no place yet: it failed while it was checked or built, which is done here
		case 1:
			node = all[0]
		}
	}
	if err := e.saveNode(ctx, d.ID, node); err != nil {
		e.log.Warn("write down which machine it failed on", "deployment", d.ID, "node", node, "err", err)
	}
	line := msg
	if to == domain.DeployCrashed {
		line = logmark.Killed(msg)
	}
	e.logs(d.ResourceID, d.ID, "stderr", line)
	return e.transition(ctx, d, to, d.Step, msg)
}

func (e *Engine) saveNode(ctx context.Context, id, node string) error {
	if node == "" {
		return nil
	}
	return e.st.Tx(ctx, func(tx store.Tx) error {
		d, err := tx.GetDeployment(ctx, id)
		if err != nil {
			return err
		}
		snap := ReadSnapshot(d)
		if snap.Foreign { // on a machine of a cluster, which is not Kild's
			return nil
		}
		snap.Node, snap.NodeName = node, ""
		if on := snap.BuiltOn; node == placement.Server && d.State == domain.DeployBuilding && on != nil && on.Node != "" && on.Node != node {
			snap.Node, snap.NodeName = on.Node, on.Name // it had no place yet, and this machine built it
		} else if node != placement.Server {
			for _, n := range e.fleet.List() {
				if n.ID == node {
					snap.NodeName = n.Name
				}
			}
		}
		raw, err := json.Marshal(&snap)
		if err != nil {
			return err
		}
		return tx.SetDeploymentSnapshot(ctx, id, raw)
	})
}

// publish emits a deployment's events without a state change (restart flags).
func (e *Engine) publish(ctx context.Context, d *domain.Deployment) {
	err := e.st.Tx(ctx, func(tx store.Tx) error {
		evs, err := e.eventsFor(ctx, tx, "deployment.updated", d)
		if err != nil || len(evs) == 0 {
			return err
		}
		return tx.Emit(evs...)
	})
	if err != nil {
		e.log.Warn("publish status", "deployment", d.ID, "err", err)
	}
}

// ---- the pipeline ----

type jobArgs struct {
	DeploymentID string `json:"deploymentId"`
	At           int64  `json:"at,omitempty"`     // cron: the scheduled time, unix seconds
	Resume       bool   `json:"resume,omitempty"` // a gate re-check: acts only on a Queued or Waiting deployment
}

func parseArgs(job *domain.Job) (jobArgs, error) {
	var a jobArgs
	if err := json.Unmarshal(job.Args, &a); err != nil || a.DeploymentID == "" {
		return a, jobs.Permanent(fmt.Errorf("bad deploy job args %s: %v", job.Args, err))
	}
	return a, nil
}

func inPipeline(s domain.DeploymentState) bool {
	switch s {
	case domain.DeployQueued, domain.DeployWaiting, domain.DeployBuilding, domain.DeployDeploying:
		return true
	}
	return false
}

// runJob drives one deployment until it is live or finished. Each step
// re-reads the stored state, so a job resumed after a crash continues where
// it stopped, and a step that lost a race (abort, supersede) re-reads.
func (e *Engine) runJob(ctx context.Context, job *domain.Job) error {
	a, err := parseArgs(job)
	if err != nil {
		return err
	}
	base := store.WithActor(ctx, "system")
	var cancel context.CancelCauseFunc
	begin := func() { // whoever decides something about it ends the step it is at
		ctx, cancel = context.WithCancelCause(base)
		e.mu.Lock()
		e.running[a.DeploymentID] = cancel
		e.mu.Unlock()
	}
	begin()
	defer func() {
		cancel(nil)
		e.mu.Lock()
		delete(e.running, a.DeploymentID)
		e.mu.Unlock()
	}()
	for {
		if errors.Is(context.Cause(ctx), errTurn) { // an update has something else to do now (place_nodes.go): read what
			begin()
		}
		d, err := e.st.GetDeployment(ctx, a.DeploymentID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !inPipeline(d.State) || a.Resume && d.State != domain.DeployQueued && d.State != domain.DeployWaiting {
			return nil // a resume that lost to another job: that job drives it
		}
		if e.hook != nil {
			if err := e.hook(ctx, string(d.State), d.ID); err != nil {
				return err
			}
		}
		snap := ReadSnapshot(d)
		done, err := e.step(ctx, d, &snap)
		if errors.Is(err, store.ErrConflict) {
			continue // a resume that lost the race returns at the check above
		}
		a.Resume = false // this job moved it past the gate: it drives the pipeline now
		if errors.Is(context.Cause(ctx), errCancelled) {
			return nil // aborted or superseded: the new state is already stored
		}
		if errors.Is(context.Cause(ctx), errTurn) {
			continue
		}
		if err != nil || done {
			return err
		}
	}
}

// step runs the work of d's current state and moves it on. done: nothing left for this job.
func (e *Engine) step(ctx context.Context, d *domain.Deployment, snap *Snapshot) (done bool, err error) {
	switch d.State {
	case domain.DeployQueued, domain.DeployWaiting:
		return e.stepQueued(ctx, d, snap)
	case domain.DeployBuilding:
		if isolate(snap) { // an isolate function fetching its code (function_seam.go)
			return e.fetchIsolate(ctx, d, snap)
		}
		img, err := e.build(ctx, d, snap)
		if err != nil {
			return true, err
		}
		if img == "" {
			return true, nil // failed and recorded
		}
		e.buildDone(d)
		_, err = e.storeImageAndMove(ctx, d, img)
		return false, err
	case domain.DeployDeploying:
		if isVM(snap) { // no image to scan, and no containers (vm_seam.go)
			return true, e.deploy(ctx, d, snap)
		}
		if held, err := e.holdForImage(ctx, d, snap); held || err != nil { // the image's scan (scan_seam.go)
			return true, err
		}
		return true, e.deploy(ctx, d, snap)
	}
	return true, nil
}

func (e *Engine) stepQueued(ctx context.Context, d *domain.Deployment, snap *Snapshot) (bool, error) {
	// One deployment in flight per resource: newer ones supersede older ones.
	inFlight := func() (store.List[*domain.Deployment], error) {
		return e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
			States: []domain.DeploymentState{domain.DeployQueued, domain.DeployWaiting, domain.DeployBuilding, domain.DeployDeploying}}, store.Page{Limit: 100})
	}
	list, err := inFlight()
	if err != nil {
		return true, err
	}
	if len(snap.Volumes) > 0 && !slices.ContainsFunc(list.Items, func(o *domain.Deployment) bool { return o.ID > d.ID }) {
		// Before it takes the place of one in flight, and again when it goes on after a wait (volume_place.go).
		if why, err := e.emptyVolumes(ctx, d, snap); err != nil {
			return true, err
		} else if why != "" {
			_, err := e.fail(ctx, d, domain.DeployFailed, why)
			return true, err
		}
		if list, err = inFlight(); err != nil { // asking may have taken a while
			return true, err
		}
	}
	for _, o := range list.Items {
		switch {
		case o.ID > d.ID:
			_, err := e.transition(ctx, d, domain.DeploySkipped, "", "Superseded by a newer deployment")
			return true, err
		case o.ID < d.ID:
			unlock := e.lockUpdate(o)
			if is, err := e.underWay(ctx, o); err != nil || is { // it has nodes already: this one is built, and waits for it (waitsForUpdate)
				unlock()
				if err != nil {
					return true, err
				}
				continue
			}
			if _, err := e.transition(ctx, o, domain.DeploySkipped, o.Step, "Superseded by "+d.ID); err != nil && !errors.Is(err, store.ErrConflict) {
				unlock()
				return true, err
			}
			unlock()
			e.cancelLocal(o.ID, errCancelled)
			e.logs(o.ResourceID, o.ID, "system", "Skipped: a newer deployment ("+d.ID+") replaces this one")
		}
	}
	if snap.Error != "" {
		_, err := e.fail(ctx, d, domain.DeployFailed, snap.Error)
		return true, err
	}
	if isolate(snap) { // an isolate-tier function: no build, no container (function_seam.go)
		return e.stepIsolate(ctx, d, snap)
	}
	if snap.Bindings[KindContainer] == "" {
		why := missingBinding(KindContainer)
		if isVM(snap) {
			why = NoVMs
		}
		_, err := e.fail(ctx, d, domain.DeployFailed, why)
		return true, err
	}
	if wait, err := e.checkGate(ctx, d, snap); wait || err != nil {
		return true, err // Waiting or failed; a gate job resumes a waiting one (deps_gate.go)
	}
	for _, w := range snap.Warnings {
		e.logs(d.ResourceID, d.ID, "system", "Warning: "+w)
	}
	inline := specOf(snap.Resource).Config.DockerfileInline != ""
	if firstOf(d.ImageDigest, snap.Image) == "" && (snap.repo() != "" || inline) {
		if img := e.reusableImage(ctx, d, snap); img != "" {
			e.logs(d.ResourceID, d.ID, "build", "Skipped the build: commit "+snap.CommitSha+" was already built ("+img+")")
			_, err := e.storeImageAndMove(ctx, d, img)
			return false, err
		}
		if n := len(functionFiles(snap.Resource)); snap.repo() == "" && n > 0 {
			e.logs(d.ResourceID, d.ID, "build", logmark.Step(fmt.Sprintf("Building the function from its files (%d)", n)))
		} else if snap.repo() == "" {
			e.logs(d.ResourceID, d.ID, "build", logmark.Step("Building the inline Dockerfile (no repository: an empty build context)"))
		} else {
			e.logs(d.ResourceID, d.ID, "build", logmark.Step("Building "+snap.repo()+"@"+firstOf(snap.Git.Branch, "default branch")))
		}
		_, err := e.transition(ctx, d, domain.DeployBuilding, "build", "Building")
		return false, err
	}
	if isVM(snap) && snap.Image == "" {
		_, err := e.fail(ctx, d, domain.DeployFailed, "This machine has no system to be made from. Pick one in Settings → System, such as debian/13/cloud, and deploy again.")
		return true, err
	}
	if firstOf(d.ImageDigest, snap.Image) == "" {
		text := "Nothing to run: the service has neither an image nor a repository. Connect a repository or set an image in its Source settings."
		if snap.Resource != nil && snap.Resource.Kind == domain.KindFunction {
			text = "Nothing to run: no runner worked out how to build this function when it was saved, because there was none, or because it was saved by an older Kild. Make sure a function runner is set up (Settings › Components), then open its Code tab and deploy it there, or save it with PUT /v1/functions/" + d.ResourceID + "."
		}
		_, err := e.fail(ctx, d, domain.DeployFailed, text)
		return true, err
	}
	if img := e.pin(ctx, d, snap); img != "" { // hold.go
		_, err := e.storeImageAndMove(ctx, d, img)
		return false, err
	}
	_, err = e.transition(ctx, d, domain.DeployDeploying, "start", "Deploying")
	return false, err
}

// reusableImage finds an image built for the same commit (skipBuilds).
func (e *Engine) reusableImage(ctx context.Context, d *domain.Deployment, snap *Snapshot) string {
	cfg := specOf(snap.Resource).Config
	if !cfg.SkipBuilds || snap.CommitSha == "" || snap.NoCache != "" || snap.BuildOn != nil || snap.ClearCache {
		return ""
	}
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID},
		store.Page{Limit: setSkipLookback.Get(e.cfg, config.Instance)})
	if err != nil {
		return ""
	}
	for _, o := range list.Items {
		os := ReadSnapshot(o)
		if o.ID != d.ID && o.ImageDigest != "" && os.CommitSha == snap.CommitSha && specOf(os.Resource).Config.RootDirectory == cfg.RootDirectory &&
			specOf(os.Resource).Config.DockerfileInline == cfg.DockerfileInline {
			return o.ImageDigest
		}
	}
	return ""
}

// storeImageAndMove records the image to run and moves to Deploying in one transaction.
func (e *Engine) storeImageAndMove(ctx context.Context, d *domain.Deployment, img string) (*domain.Deployment, error) {
	var out *domain.Deployment
	err := e.st.Tx(ctx, func(tx store.Tx) error {
		cur := *d
		cur.ImageDigest, cur.Message = img, "Image ready"
		if err := tx.UpdateDeploymentProgress(ctx, &cur); err != nil {
			return err
		}
		var err error
		out, err = e.transitionTx(ctx, tx, &cur, domain.DeployDeploying, "start", "Deploying")
		return err
	})
	return out, err
}

// ConnectMsg is an error's message without connect's code in front.
func ConnectMsg(err error) string { return connectMsg(err) }

func connectMsg(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// unavailable reports errors worth retrying (the component is restarting).
func unavailable(err error) bool {
	return connect.CodeOf(err) == connect.CodeUnavailable || connect.CodeOf(err) == connect.CodeDeadlineExceeded
}
