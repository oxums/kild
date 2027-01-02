// Package api is Kild's HTTP API: REST operations registered with Huma v2 on
// net/http (OpenAPI 3.1 at /v1/openapi.json, docs at /v1/docs), the live hub
// at /v1/live and /v1/live/stream, and the embedded web app.
//
// Conventions (docs/11-platform-core.md "API"):
//   - Errors are RFC 9457 problem documents (application/problem+json) with a
//     stable machine-readable `code` next to the human `title` and `detail`.
//   - Lists take `after` and `limit` and return `next` (cursor pagination).
//   - Every POST honours an `Idempotency-Key` header (retries replay the first answer).
//   - Versioned objects carry an `ETag`; writes accept `If-Match` (412 when stale).
//   - Destructive operations need an explicit confirmation (`confirm` query or body
//     field); without it they answer 428 with code `confirmation_required`.
//
// Huma's operation registry (api.OpenAPI()) is the one list of operations:
// the TypeScript client is generated from it, and the CLI and MCP tools will be.
package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"path"
	"reflect"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/automations"
	"github.com/oxums/kild/core/backup"
	"github.com/oxums/kild/core/build"
	"github.com/oxums/kild/core/buildnodes"
	"github.com/oxums/kild/core/chatops"
	"github.com/oxums/kild/core/coding"
	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/component/index"
	"github.com/oxums/kild/core/config"
	kconnect "github.com/oxums/kild/core/connect"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/dns"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/dr"
	"github.com/oxums/kild/core/egress"
	"github.com/oxums/kild/core/events"
	"github.com/oxums/kild/core/fixes"
	"github.com/oxums/kild/core/functions"
	"github.com/oxums/kild/core/gates"
	"github.com/oxums/kild/core/inspector"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/live"
	"github.com/oxums/kild/core/mesh"
	"github.com/oxums/kild/core/nodematch"
	"github.com/oxums/kild/core/nodes"
	"github.com/oxums/kild/core/peerauth"
	"github.com/oxums/kild/core/peers"
	"github.com/oxums/kild/core/pgha"
	"github.com/oxums/kild/core/pgupgrade"
	"github.com/oxums/kild/core/pitr"
	"github.com/oxums/kild/core/previews"
	"github.com/oxums/kild/core/queue"
	"github.com/oxums/kild/core/reglogin"
	"github.com/oxums/kild/core/rotation"
	"github.com/oxums/kild/core/router/edge"
	"github.com/oxums/kild/core/sandbox"
	"github.com/oxums/kild/core/secrets"
	"github.com/oxums/kild/core/static"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/telemetry/ql"
	"github.com/oxums/kild/core/termshare"
	"github.com/oxums/kild/core/timetravel"
	"github.com/oxums/kild/core/toolcache"
	"github.com/oxums/kild/core/update"
	"github.com/oxums/kild/core/vmdisplay"
	"github.com/oxums/kild/core/waf"
	agentv1 "github.com/oxums/kild/gen/kild/agent/v1"
)

var (
	setMaxBody = config.NewInt("api.request.max_body", 4<<20,
		config.Desc("Maximum request body", "Larger request bodies are refused with 413."),
		config.UnitOf("bytes"), config.Range(1<<10, 1<<30), config.IsAdvanced())
	setTrustedOrigins = config.NewString("server.http.trusted_origins", "",
		config.Desc("Trusted browser origins", "Comma-separated origins also allowed to call the API with the session cookie and open the live socket, e.g. http://localhost:5173. The server's own origin is always allowed."),
		config.NeedsRestart())
	setTrustForwarded = config.NewBool("server.http.trust_forwarded", false,
		config.Desc("Trust X-Forwarded-For", "Read the client address from X-Forwarded-For / X-Real-IP. Turn on only behind a reverse proxy that sets them."))
	setDocsRenderer = config.NewEnum("api.docs.renderer", huma.DocsRendererScalar,
		[]string{huma.DocsRendererScalar, huma.DocsRendererStoplightElements, huma.DocsRendererSwaggerUI},
		config.Desc("API docs viewer", "The interactive viewer served at /v1/docs."), config.NeedsRestart())
)

// Options wire a Server.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Bus    *events.Bus
	Jobs   *jobs.Runner    // the deploy engine registers its handlers here; nil: deployments stay queued
	Host   *component.Host // nil: component operations answer 503
	// Agent reaches the host-side components the kild agent runs (container, volumes, network); nil: none.
	Agent   deploy.AgentConn
	Version string
	Logger  *slog.Logger
	Web     fs.FS // the built web app (index.html at the root); nil: API only
	// ExtraOrigins are trusted on top of server.http.trusted_origins (kild dev adds Vite's).
	ExtraOrigins []string
	// Keys is the master keyring (recovery key, rotation); nil: those operations answer 503.
	Keys *secrets.Keyring
	// DataDir holds keys/master.key, for rotation.
	DataDir string
}

// Server is the API. Build with New, mount Handler, call Start and Shutdown.
type Server struct {
	st      store.Store
	cfg     *config.Resolver
	bus     *events.Bus
	jobs    *jobs.Runner
	host    *component.Host
	agent   deploy.AgentConn
	version string
	log     *slog.Logger
	web     fs.FS
	origins []string
	keys    *secrets.Keyring
	dataDir string
	keyMu   sync.Mutex // one rotation at a time

	limiter  *build.Limiter      // builder.limits.* (build_limits.go, D393)
	isolator *build.Isolator     // builder.isolation (build_isolation.go, D359); nil without a data directory
	builders *buildnodes.Manager // which machine builds (ops_build_machines.go, D412); nil without a data directory
	deploy   *deploy.Engine      // the deploy engine (core/deploy)
	builds   *buildState         // source events, webhooks, uploads (ops_build.go)

	compIndex *index.Service // the component index (ops_index.go, D362); nil without a host

	Auth  *auth.Service
	Authz *authz.Authorizer
	Hub   *live.Hub

	api        huma.API
	mux        *http.ServeMux
	idem       *idempotency
	index      *resourceIndex
	logs       *logBuffer
	comps      *componentHistory
	traffic    *trafficRecorder
	obs        *obs
	p2         apiP2              // tokens, webhooks, notifications (ops_notify_init.go)
	team       teamP2             // teams, quotas, SSO, audit (ops_team_init.go)
	iex        *dr.Service        // instance exports (ops_backup_instance.go); nil without a keyring
	access     accessP2           // web terminal, file browser, SSH gateway (ops_shell.go)
	termShares *termshare.Service // guests in a terminal (ops_termshare.go, D402)
	displays   *vmdisplay.Manager // screens of virtual machines (ops_vm_display.go, D396)
	su         suState            // superuser setups: raw log captures (ops_superuser.go)
	door       selfDoor           // the tunnel door: Kild's own names through an exposure (ops_publish_kild.go, D138)
	backups    *backup.Service    // volume and database backups (ops_backup.go)
	pitr       *pitr.Manager      // point-in-time recovery (ops_pitr.go, D351)
	pgupgrade  *pgupgrade.Manager // Postgres major version upgrades (ops_pg_upgrade.go, D364)
	pgha       *pgha.Manager      // Postgres high-availability groups (ops_pgha.go, D360)

	timetravel *timetravel.Manager // points in time of an environment, and going back to one (ops_timetravel.go, D379)

	regs    *reglogin.Service // logins for container registries (ops_registry_logins.go, D372)
	cache   cacheState        // build cache usage, registry pull-through cache, image auto-update (ops_cache.go)
	layers  layerState        // the layers BuildKit keeps (ops_layers.go)
	obs2    *obsP2            // OTLP receiver and exporters, traces, monitors, dashboards (ops_traces.go)
	storage storageP2         // S3 gateway, buckets, keys (ops_buckets.go)
	data    dataState         // database sizes for the database storage quota (ops_dbsize.go)
	runops  *runopsState      // cron monitoring, memory policy (ops_cronmon.go, ops_memory.go)
	edge    *edge.Service     // router rules, pages, maintenance, uploaded certificates (ops_router.go, ops_certs.go)
	dns     *dns.Service      // DNS providers: custom domains' records, DNS-01 (ops_dns.go, D201)
	gate    *gateState        // challenge providers, clearance keys, GeoIP (ops_gate.go)
	svcAcc  *accessState      // access policies and share links (ops_access.go, ops_share.go, D199)
	vols    volUsageCache     // measured volume usage (volume_usage.go)

	previews *previews.Manager // PR environments (ops_previews.go)
	gates    *gates.Gates      // deploy gates: approvals, windows, schedules, dependencies (ops_gates.go)
	scan     *scanState        // image scanning and base image watch (ops_scan.go, D203, D204)
	an       *analyticsState   // router analytics and per-project data files (ops_analytics.go, D202)
	egress   *egress.Service   // egress policy, address check and accounting (ops_egress.go, D89)
	src      *sourcesState     // GitHub repository cache, shared with repoGate (ops_sources.go, ops_envs_sources.go)
	rot      *rotation.Engine  // secret rotation (ops_rotation.go, D205)

	updates *update.Checker // self-update status, checks and requests (ops_update.go)

	chatops     *chatops.Service  // chat operations: Discord and Slack (ops_chat.go, D209)
	conn        *kconnect.Service // kild connect: devices and tunnels (ops_connect.go, D211)
	connStreams connectStreams    // kild connect http mode: open WebSockets per device (ops_connect_stream.go, D312)

	insp *inspector.Service // the webhook inspector: recordings, replays, capture URLs (ops_inspector.go, D210)
	waf  *waf.Service       // the web application firewall's route check and stage checks (ops_waf.go, D217)

	sandboxes *sandbox.Manager // sandboxes on c/gvisor (ops_sandbox.go, D90)
	aiP3      *aiP3            // model providers, assistant, coding tasks, MCP (ops_ai.go, ops_coding.go, ops_mcp.go)
	devbx     *coding.Devboxes // dev boxes: devcontainer.json, prebuilds, idle stop (ops_devboxes.go, D212)

	fn    *functions.Service // functions: deploy seam, triggers, invocations (ops_functions.go)
	queue queue.Queue        // message queues: the table queue, routed to queue resources by name (ops_queue.go, core/queues)
	qr    *queuesState       // queue resources and the data API (ops_queues.go, D207)

	// Static sites: deploy seams, kild static-serve, uploads (ops_static.go, D208).
	static     *static.Service
	staticRead *static.Server

	stop    context.CancelFunc
	wg      sync.WaitGroup
	compEvs chan component.Event

	statusPage statusCache // the public status page's cache (ops_status.go)

	// Other machines (ops_nodes.go, D350): the last answers of each, and which sandboxes are there.
	nodes      *nodes.Service
	nodeComps  answers[[]*agentv1.ComponentInstance]
	nodeImages answers[[]*agentv1.Image]
	nodePlaced atomic.Pointer[map[string]map[string]string]
	mesh       *mesh.Service   // the network between nodes (ops_mesh.go, D353)
	fleet      *deploy.Fleet   // which machine runs what (ops_placement.go, D356)
	match      *nodematch.Book // what running work asked for on the nodes (D514)
	own        nodematch.Meter // the server's own machine
	labelling  sync.Mutex      // around a change of its labels, which reads them first
	routers    *nodeRouters    // of nodes that accept public traffic or carry ports (ops_routers.go)
	probes     *portProbes     // whether people outside get to the public ports (port_probes.go)
	switches   portSwitches    // services on their way to the server their port opens on (ops_ports_switch.go)
	gpus       gpuWatch        // what was said about the GPUs that services have (ops_gpu.go)
	pulls      nodePulls
	// behindProxy is the host a request came to through Cloudflare, so other
	// machines reach only the web there (nodeProxied).
	behindProxy atomic.Pointer[string]

	spinImports atomic.Int32         // running now (ops_imports_spin.go, D367)
	fixRuns     atomic.Int32         // checks that run now (ops_fix_checks.go, D399)
	sleepTurns  sync.Map             // environment → *sync.Mutex, one edit of its sleep schedule at a time (ops_envs_sleep.go)
	fixAsks     sync.Map             // deployment:user → *fixAsk, the model's answers people wait for (ops_fix_suggest.go)
	automations *automations.Service // triggers that start coding tasks (ops_automations.go, D354)
	peers       *peers.Service       // the Instances page: other Kilds (ops_peers.go, D377)
	peerPages   peerPages            // whose pages may ask this one (cors.go)
	issuer      *peerauth.Service    // signs people in on other instances (ops_peerauth.go, D388)
	sessionOver bell                 // sessions ended (lasting.go)
	instID      atomic.Value         // this instance's id (instanceID)
}

// New builds the server and registers every operation.
func New(o Options) (*Server, error) {
	if o.Store == nil || o.Bus == nil {
		return nil, errors.New("api: Store and Bus are required")
	}
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	o.Config.WorkspacesFrom(func(projectID string) (string, error) {
		p, err := o.Store.GetProject(context.Background(), projectID)
		if err != nil {
			return "", err
		}
		return p.WorkspaceID, nil
	})
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	s := &Server{st: o.Store, cfg: o.Config, bus: o.Bus, jobs: o.Jobs, host: o.Host, agent: o.Agent, version: o.Version,
		log: o.Logger.With("area", "api"), web: o.Web, compEvs: make(chan component.Event, 1024), keys: o.Keys, dataDir: o.DataDir}
	for _, v := range strings.Split(setTrustedOrigins.Get(s.cfg, config.Instance), ",") {
		if v = strings.TrimSpace(v); v != "" {
			s.origins = append(s.origins, v)
		}
	}
	s.origins = append(s.origins, o.ExtraOrigins...)
	s.Auth = auth.New(auth.Options{Store: s.st, Config: s.cfg, ClientIP: s.clientIP})
	s.Authz = authz.New(s.st)
	s.index = newResourceIndex(s.st)
	s.Authz.ResourceEnv = s.index.env
	s.logs = newLogBuffer(s.cfg, s.bus)
	s.nodes = s.newNodes()
	s.mesh = s.newMesh()
	s.fleet = s.newFleet()
	s.match = nodematch.NewBook(s.st, s.log.With("area", "nodes")) // what running work asked for on the nodes (ops_node_match.go, D514)
	s.limiter = s.newLimiter()
	s.regs = s.newRegistryLogins()
	s.builders = s.newBuilders()
	s.deploy = s.newEngine()
	s.routers = newNodeRouters(s)
	s.probes = newPortProbes(s)
	s.switches.live = map[string]*PortSwitch{}
	s.deploy.SetNodeRouters(s.routers)
	s.initTelemetry()
	s.comps = newComponentHistory(s.cfg)
	s.traffic = newTrafficRecorder(s.st)
	s.idem = newIdempotency(s.st, s.cfg, s.log)
	s.Hub = live.New(live.Options{
		Bus:     s.bus,
		Config:  s.cfg,
		Version: s.version,
		Logger:  o.Logger,
		Authenticate: func(r *http.Request) (live.Caller, error) {
			if p := principalFrom(r.Context()); p != nil {
				return p, nil
			}
			return nil, auth.ErrUnauthenticated
		},
		Revalidate: func(ctx context.Context, c live.Caller) error { return s.Auth.Revalidate(ctx, c.(*auth.Principal)) },
		Authorize: func(ctx context.Context, c live.Caller, topic string) bool {
			return s.Authz.Topic(ctx, c.(*auth.Principal), topic)
		},
		Visible: func(ctx context.Context, c live.Caller, ev *domain.Event) bool {
			return s.Authz.Event(ctx, c.(*auth.Principal), ev)
		},
		OriginPatterns: func() []string { return originHosts(s.origins) },
		Producers:      []live.Producer{&metricsProducer{s}, &wiresProducer{s}, &runtimeLogProducer{s}},
		Backfill: func(ctx context.Context, _ live.Caller, topic string, fromSeq uint64) []domain.Event {
			return s.logs.backfill(ctx, topic, fromSeq)
		},
	})
	if s.jobs != nil {
		s.jobs.Handle(jobIdemPrune, s.idem.prune)
	}
	s.initAPIP2()
	s.initPeers()
	s.initTeam()
	s.initAccess()
	s.initTermShare() // after initAccess: its terminal manager
	s.initVMDisplay()
	s.initUpdate()
	s.initObsP2()  // after initTelemetry (pipeline) and initAPIP2 (notify)
	s.initRunops() // after initObsP2 (monitors)
	// After initObsP2: chains deploy.WorkloadEnv (ops_functions.go).
	s.initFunctions()
	s.initServiceLinks() // ai_service.go
	s.mux = http.NewServeMux()
	s.api = s.newHuma()
	s.register()
	return s, nil
}

// OpenAPI returns the spec as JSON (for `kild openapi` and client generation).
func (s *Server) OpenAPI() ([]byte, error) { return s.api.OpenAPI().MarshalJSON() }

// Start runs background work: the component event bridge, the resource
// index (warmed now; kept current by the store's commit hook, registered in
// New because hooks cannot be removed) with its safety-net rebuild, and the
// Idempotency-Key cleanup.
func (s *Server) Start(ctx context.Context) {
	ctx, s.stop = context.WithCancel(ctx)
	if err := s.index.refresh(ctx); err != nil {
		s.log.Warn("resource index", "err", err)
	}
	s.wg.Add(3)
	go func() { defer s.wg.Done(); s.index.rebuildLoop(ctx, s.cfg) }()
	go func() { defer s.wg.Done(); s.trafficLoop(ctx) }()
	go func() { defer s.wg.Done(); s.idem.pruneLoop(ctx, s.jobs) }()
	s.startNodes(ctx) // other machines, before anything on them is looked at (ops_nodes.go, D350)
	s.deploy.Start(ctx)
	s.startBuild(ctx)
	s.startTelemetry(ctx)
	s.startAPIP2(ctx)
	s.startUpdate(ctx)
	if s.iex != nil {
		s.iex.Start(ctx) // instance exports: recover interrupted ones, run the schedule
	}
	s.startTeam(ctx)
	s.startPreviews(ctx)
	s.startEnvLife(ctx)   // envlife: schedule and lifetime tick (ops_envs_life_init.go)
	s.gates.Start(ctx)    // re-checks waiting deployments (ops_gates.go)
	s.startScan(ctx)      // scanner tools, daily re-check (ops_scan.go)
	s.startIssues(ctx)    // before startAnalytics, which closes the project data files at the end (ops_issues.go, D375)
	s.startWorkflows(ctx) // likewise (ops_workflows.go, D380)
	s.startAnalytics(ctx) // counting and flushing (ops_analytics.go, D202)
	s.startCache(ctx)
	s.startObsP2(ctx)
	s.startStorage(ctx)      // bucket reconcile and grace-period erase (ops_buckets.go)
	s.startData(ctx)         // database sizes and quota (ops_dbsize.go)
	s.startPITR(ctx)         // continuous archives of Postgres databases (ops_pitr.go, D351)
	s.startPGUpgrade(ctx)    // old volumes of upgraded databases (ops_pg_upgrade.go, D364)
	s.startPGHA(ctx)         // watching groups, and changes a restart interrupted (ops_pgha.go, D360)
	s.startRunops(ctx)       // cron ping cleanup, host memory pressure (ops_cronmon.go)
	s.startRouter(ctx)       // uploaded certificate expiry warnings (ops_router.go)
	s.startDNS(ctx)          // DNS records of custom domains (ops_dns.go, D201)
	s.startChat(ctx)         // chat operations: interrupted interactions, deployment messages (ops_chat.go, D209)
	s.startSvcAccess(ctx)    // share links' expiry (ops_access.go, D199)
	s.startVMDisplay(ctx)    // who looks at a machine's screen still may (ops_vm_display.go, D396)
	s.startTermShare(ctx)    // guests in terminals: what a restart left open, access checks (ops_termshare.go, D402)
	s.startTCPAddresses(ctx) // TCP addresses: usage, closing connections on shutdown (ops_tcphttp.go, D324)
	s.startRotation(ctx)     // rotation schedules and age warnings (ops_rotation.go, D205)
	s.startInsight(ctx)      // right-sizing refresh (ops_insight.go, D214)
	s.startQueries(ctx)      // log-based metrics: reload, send intervals (ops_queries.go, D213)
	s.startEgress(ctx)       // egress accounting (ops_egress.go, D89)
	s.startStatusPage(ctx)   // status page uptime recorder (ops_status_uptime.go, D188)
	s.startSandboxes()       // sandbox timeouts (ops_sandbox.go, D90)
	s.startAI(ctx)           // coding tasks: recover interrupted ones (ops_ai.go)
	s.startPeers(ctx)        // watching other instances (ops_peers.go, D377)
	s.startImageKeeper(ctx)  // what no prune may take, told to every node (ops_images.go, D373)
	s.startAutomations(ctx)  // after startAI: interrupted runs are tried again (ops_automations.go, D354)
	s.startDevboxes(ctx)     // dev boxes: interrupted setups, the idle probe (ops_devboxes.go, D292)
	// Queue reconcile, metrics and push delivery (ops_queues.go, D207).
	s.startQueueResources(ctx)
	s.startStatic(ctx)  // kild static-serve and the cleanup of unused site files (ops_static.go, D208)
	s.startConnect(ctx) // kild connect: expired devices and tunnel peers (ops_connect.go, D211)
	// The webhook inspector's recording writer, capture URL forwards and cleanup (ops_inspector.go, D210).
	s.startInspector(ctx)
	// Function triggers and runners (ops_functions.go).
	s.startFunctions(ctx)
	s.startTimeTravel(ctx) // after all that a run stops and starts: one that a restart interrupted goes on (ops_timetravel.go, D379)
	if s.host != nil {
		cancel := s.host.OnEvent(func(e component.Event) {
			select {
			case s.compEvs <- e:
			default: // never block the supervisor; the next state event carries the full snapshot
			}
		})
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer cancel()
			s.bridgeComponents(ctx)
		}()
		s.compIndex.Start(ctx) // interrupted updates, then the scheduled checks (ops_index.go, D362)
	}
}

// Shutdown says goodbye to live clients and stops background work.
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.Hub.Shutdown(ctx)
	s.stopAccess()
	if s.stop != nil {
		s.stop()
	}
	s.deploy.Stop()
	s.stopDoor()   // the tunnel door, after the last route sync could reopen it (ops_publish_kild.go)
	s.sbx().Halt() // a save in progress ends on its own machine; before what waits for one
	s.stopAI()     // coding tasks, before their sandboxes (ops_ai.go)
	s.stopChat(ctx)
	s.stopDevboxes()
	s.stopSandboxes()
	if s.iex != nil {
		s.iex.Stop()
	}
	s.wg.Wait()
	if s.obs != nil && s.obs.pipe != nil {
		s.obs.pipe.Last() // what ended while Kild stopped: a step that was let finish, and its run
	}
	if s.compIndex != nil {
		s.compIndex.Stop()
	}
	return err
}

// ---- HTTP plumbing ----

// Handler is the root handler: middleware, API, live hub and web app.
func (s *Server) Handler() http.Handler {
	h := http.Handler(s.mux)
	h = s.statusPageHandler(h) // the public status page at statuspage.path (ops_status.go)
	h = s.idem.middleware(h)
	h = s.authenticate(h)
	cop := http.NewCrossOriginProtection() // Sec-Fetch-Site / Origin check against CSRF (Go 1.25)
	for _, o := range s.origins {
		if err := cop.AddTrustedOrigin(o); err != nil {
			s.log.Warn("ignoring trusted origin", "origin", o, "err", err)
		}
	}
	cop.AddInsecureBypassPattern("/fn/")   // public function triggers (ops_functions.go): anonymous, no cookie reaches them
	cop.AddInsecureBypassPattern(HookPath) // webhooks of workflows: the same (ops_workflows_triggers.go)
	// The data API: bearer resource tokens only, never a cookie, so nothing to forge.
	cop.AddInsecureBypassPattern("/v1/data/")
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, http.StatusForbidden, "cross_origin", "Cross-origin request refused",
			"This request came from another site. Add its origin to server.http.trusted_origins if it is yours.")
	}))
	h = cop.Handler(h)
	h = s.peerCORS(h) // the Instances pages of other Kilds (cors.go, D377)
	h = s.limitBody(h)
	h = s.issueIngest(h) // errors from Sentry's SDKs: before every cookie and token (ops_issues_ingest.go, D384)
	return s.recover(h)
}

func (s *Server) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.Error("panic in handler", "path", r.URL.Path, "panic", v, "stack", string(debug.Stack()))
				writeProblem(w, http.StatusInternalServerError, "internal", "Internal error", "The server hit a bug. It has been logged.")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody && !ownBodyLimit(r.URL.Path) && !functionCall(r) && !artifactUpload(r) && !toolcache.IsGatewayPath(r.URL.Path) && !isChatIngest(r.URL.Path) { // the gateway: toolcache.blob.max_bytes
			r.Body = http.MaxBytesReader(w, r.Body, int64(setMaxBody.Get(s.cfg, config.Instance)))
		}
		next.ServeHTTP(w, r)
	})
}

type (
	principalKey struct{}
	reqKey       struct{}
)

// requestFrom returns the HTTP request behind an operation (headers, TLS, address).
func requestFrom(ctx context.Context) *http.Request {
	r, _ := ctx.Value(reqKey{}).(*http.Request)
	if r == nil {
		r, _ = http.NewRequest(http.MethodGet, "/", nil)
	}
	return r
}

// authenticate resolves the caller once per request; anonymous requests pass
// through and operations that need a caller answer 401.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		if gw := s.gatewayHandler(r.URL.Path); gw != nil { // tool caches check their own tokens, on the raw path (ops_toolcache.go)
			gw.ServeHTTP(w, r)
			return
		}
		if c := s.captureHandler(r.URL.Path); c != nil { // capture URLs: the token is the credential (ops_inspector.go, D278)
			c.ServeHTTP(w, r)
			return
		}
		if d := s.dataHandler(r.URL.Path); d != nil { // the data API checks resource tokens itself (ops_queues.go, core/dataapi)
			d.ServeHTTP(w, r)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), reqKey{}, r))
		r = r.WithContext(s.auditClient(r, nil))                                  // address and user agent for audit entries (core/audit)
		if _, _, basic := r.BasicAuth(); r.URL.Path == issuerTokenPath && basic { // the other instance's secret (ops_peerauth.go)
			next.ServeHTTP(w, r)
			return
		}
		over := s.sessionOver.wait()
		p, err := s.Auth.Authenticate(r)
		switch {
		case err == nil:
			ctx := s.auditClient(r, p)
			if p.Session != nil || p.ThroughMain() {
				var done context.CancelFunc
				ctx, done = s.whileSignedIn(ctx, p, over)
				defer done()
			}
			ctx = context.WithValue(ctx, principalKey{}, p)
			r = r.WithContext(store.WithActor(ctx, p.User.ID))
		case errors.Is(err, auth.ErrPeerToken):
			writeProblem(w, http.StatusForbidden, "peer_token", "This token may not do this", "It cannot be used here: "+err.Error()+".")
			return
		case errors.Is(err, auth.ErrUnauthenticated), errors.Is(err, auth.ErrDisabled):
			if r.Header.Get("Authorization") != "" { // a bad token is an error, not anonymity
				w.Header().Set("WWW-Authenticate", `Bearer realm="kild"`)
				writeProblem(w, http.StatusUnauthorized, "unauthenticated", "Not signed in", err.Error())
				return
			}
		default:
			s.log.Error("authenticate", "err", err)
			writeProblem(w, http.StatusServiceUnavailable, "unavailable", "Sign-in check failed", "Try again in a moment.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func principalFrom(ctx context.Context) *auth.Principal {
	p, _ := ctx.Value(principalKey{}).(*auth.Principal)
	return p
}

// me returns the caller or a 401 problem.
func me(ctx context.Context) (*auth.Principal, error) {
	if p := principalFrom(ctx); p != nil {
		return p, nil
	}
	return nil, auth.ErrUnauthenticated
}

func (s *Server) clientIP(r *http.Request) string {
	if setTrustForwarded.Get(s.cfg, config.Instance) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first, _, _ := strings.Cut(xff, ",")
			if ip := strings.TrimSpace(first); net.ParseIP(ip) != nil {
				return ip
			}
		}
		if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); net.ParseIP(ip) != nil {
			return ip
		}
	}
	return auth.RemoteIP(r)
}

// originHosts turns "http://localhost:5173" into "localhost:5173" for websocket.AcceptOptions.
func originHosts(origins []string) []string {
	out := make([]string, 0, len(origins))
	for _, o := range origins {
		if _, rest, ok := strings.Cut(o, "://"); ok {
			out = append(out, rest)
		} else {
			out = append(out, o)
		}
	}
	return out
}

func (s *Server) newHuma() huma.API {
	cfg := huma.DefaultConfig("Kild API", s.version)
	cfg.CreateHooks = nil // no $schema links in bodies: clients get plain objects
	cfg.Components.Schemas = huma.NewMapRegistry("#/components/schemas/", schemaNamer)
	cfg.OpenAPIPath = "/v1/openapi"
	cfg.DocsPath = "/v1/docs"
	cfg.SchemasPath = "/v1/schemas"
	cfg.DocsRenderer = setDocsRenderer.Get(s.cfg, config.Instance)
	cfg.Info.Description = "Everything the Kild dashboard does goes through this API. Authenticate with the session cookie " +
		"(browser) or `Authorization: Bearer kild_pat_…` (personal or project token). Errors are RFC 9457 problem documents with a " +
		"stable `code`. Live data: one WebSocket at `/v1/live` (binary protobuf, kild.live.v1) or HTTP streams at `/v1/live/stream`."
	cfg.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		"bearer":  {Type: "http", Scheme: "bearer", Description: "A personal or project token: kild_pat_… / kild_prj_…"},
		"session": {Type: "apiKey", In: "cookie", Name: auth.CookieName, Description: "The browser session cookie (named __Host-kild_session over HTTPS)."},
	}
	cfg.Security = []map[string][]string{{"bearer": {}}, {"session": {}}}
	huma.NewError = newProblem
	api := humago.New(s.mux, cfg)
	api.UseMiddleware(s.lastingFirst)
	return api
}

// schemaNamer names schemas like Huma does, prefixing types from packages
// whose names collide (livev1.LogLine and component.LogLine both exist).
func schemaNamer(t reflect.Type, hint string) string {
	name := huma.DefaultSchemaNamer(t, hint)
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	prefix := map[string]string{"pgupgrade": "Upgrade", "pgha": "HA", "livev1": "Live", "component": "Component", "componentv1": "ComponentV1", "schema": "Schema", "templates": "Template", "dbx": "DB", "tokens": "Tokens", "iac": "IaC", "gates": "Gate", "scan": "Scan", "geoip": "GeoIP", "analytics": "Analytics", "dns": "DNS", "rotation": "Rotation", "queues": "Queue", "chatops": "Chat", "connect": "Connect", "insight": "Insight", "checks": "Check", "probe": "Probe", "index": "Index", "peers": "Peer", "peerauth": "Issuer", "layers": "Layer", "workflows": "Workflow", "timetravel": "Travel", "nodematch": "Match"}[path.Base(t.PkgPath())]
	if prefix != "" && !strings.HasPrefix(name, prefix) {
		name = prefix + name
	}
	// Any other clash (packages keep adding Check, Plan, Report…): the first package to claim a
	// name keeps it, later ones get their package name in front, so existing names never move.
	if t.Name() != "" && t.PkgPath() != "" {
		if first, taken := schemaOwners.LoadOrStore(name, t.PkgPath()); taken && first != t.PkgPath() {
			pkg := path.Base(t.PkgPath())
			name = strings.ToUpper(pkg[:1]) + pkg[1:] + name
		}
	}
	return name
}

// schemaOwners maps a schema name to the package path of the type that took it first.
var schemaOwners sync.Map

// ---- problems (RFC 9457) ----

// Problem is an RFC 9457 problem document with Kild's extension members.
type Problem struct {
	huma.ErrorModel
	Code       string            `json:"code,omitempty" doc:"Stable machine-readable error code, e.g. not_found, conflict, confirmation_required."`
	Conflicts  []domain.Conflict `json:"conflicts,omitempty" doc:"For changeset conflicts: each clashing JSON Pointer with base, head and mine values."`
	RetryAfter int               `json:"retryAfterSeconds,omitempty" doc:"When to retry (also sent as Retry-After)."`
	Dependents []Dependent       `json:"dependents,omitempty" doc:"For has_dependents: the resources that wait for the one being deleted (dependsOn)."`
	Hint       *fixes.Hint       `json:"hint,omitempty" doc:"A known failure (D146): what it is, why it happens and the steps (with exact commands) that fix it. The detail keeps the raw error."`
	Docs       string            `json:"docs,omitempty" doc:"The place in Kild's guide that explains this error (docs.base_url)."`
	// QueryUsers: for has_dependents on a saved query (D280), what follows it.
	QueryUsers []QueryUser `json:"queryUsers,omitempty" doc:"For has_dependents on a saved query: the dashboards, monitors and release analyses that follow it."`
	// Diagnostics: for invalid_query on telemetry queries, each problem with where, why, the fix and corrected queries (D155).
	Diagnostics []ql.Diagnostic `json:"diagnostics,omitempty" doc:"For invalid_query on a telemetry query: each error with its place in the query, why, how to fix it and corrected queries."`
}

func newProblem(status int, msg string, errs ...error) huma.StatusError {
	p := &Problem{ErrorModel: huma.ErrorModel{Status: status, Title: http.StatusText(status), Detail: msg}, Code: codeFor(status)}
	for _, e := range errs {
		if e == nil {
			continue
		}
		var d *huma.ErrorDetail
		if errors.As(e, &d) {
			p.Errors = append(p.Errors, d)
		} else {
			p.Errors = append(p.Errors, &huma.ErrorDetail{Message: e.Error()})
		}
	}
	if status == http.StatusUnprocessableEntity && p.Code == "invalid" && len(p.Errors) > 0 {
		p.Code = "validation_failed"
	}
	p.Type = "urn:kild:problem:" + p.Code
	p.Hint = fixes.Explain(msg)
	return p
}

func codeFor(status int) string {
	switch status {
	case 400:
		return "bad_request"
	case 401:
		return "unauthenticated"
	case 403:
		return "forbidden"
	case 404:
		return "not_found"
	case 409:
		return "conflict"
	case 412:
		return "precondition_failed"
	case 413:
		return "too_large"
	case 422:
		return "invalid"
	case 428:
		return "confirmation_required"
	case 429:
		return "rate_limited"
	case 503:
		return "unavailable"
	}
	if status >= 500 {
		return "internal"
	}
	return "error"
}

func problem(status int, code, title, detail string) *Problem {
	p := newProblem(status, detail).(*Problem)
	p.Code, p.Title, p.Type = code, title, "urn:kild:problem:"+code
	return p
}

// fail maps domain and store errors to problems. Unknown errors are logged
// and become a 500 without internals.
func (s *Server) fail(err error) error {
	if err == nil {
		return nil
	}
	var hp huma.StatusError
	if errors.As(err, &hp) {
		return err
	}
	var pe interface {
		Problem() (int, string, string, string)
	} // errors that explain themselves (quota, teams, sso)
	if errors.As(err, &pe) {
		status, code, title, detail := pe.Problem()
		return problem(status, code, title, detail)
	}
	var ce *domain.ConflictError
	var rl *auth.RateLimitError
	var mbe *http.MaxBytesError
	var ice *component.InvalidConfigError
	var cfe *configError
	switch {
	case errors.As(err, &ce):
		p := problem(409, "changeset_conflict", "Changes clash with a newer revision",
			ce.Error()+". Review the clashing values, then edit or discard them and apply again.")
		p.Conflicts = ce.Conflicts
		return p
	case errors.As(err, &rl):
		p := problem(429, "rate_limited", "Too many attempts", rl.Error())
		p.RetryAfter = int(rl.RetryAfter.Seconds()) + 1
		return huma.ErrorWithHeaders(p, http.Header{"Retry-After": {fmt.Sprint(p.RetryAfter)}})
	case errors.As(err, &mbe):
		return problem(413, "too_large", "Request too large", err.Error())
	case errors.As(err, &ice):
		p := problem(422, "invalid_config", "Configuration not valid", ice.Error())
		if ice.Diagnostics != nil {
			for _, d := range ice.Diagnostics.Errors {
				p.Errors = append(p.Errors, &huma.ErrorDetail{Message: d.GetMessage(), Location: d.GetPath()})
			}
		}
		return p
	case errors.Is(err, auth.ErrConfirm): // before ErrUnauthenticated, which may be around it
		return problem(403, "confirm_password", "Enter your password for this instance first",
			"You came in through the main instance, and this either still works when that session is over or changes who gets in here. So your password for this instance comes first, once per browser and peers.signin.confirm_every: the dashboard asks for it, and a script sends it to POST /v1/peers/main/confirm. Without a password here, sign out and sign in with your other provider, or ask an admin here for a link to set one.")
	case errors.Is(err, auth.ErrMainAdmins):
		return problem(403, "main_admins_never", "Admins sign in here with their own password",
			"Owners and admins of this instance do not come in through the main one: peers.signin.admins is set to never. Sign in with your password for this instance.")
	case errors.Is(err, auth.ErrUnauthenticated):
		return problem(401, "unauthenticated", "Not signed in", "Sign in, or send a token as Authorization: Bearer kild_pat_….")
	case errors.Is(err, auth.ErrInvalidCredentials):
		return problem(401, "invalid_credentials", "Wrong email or password", "Check both and try again.")
	case errors.Is(err, auth.ErrWrongPassword):
		return problem(403, "wrong_password", "Wrong password", "Enter your current password to confirm.")
	case errors.Is(err, auth.ErrDisabled):
		return problem(403, "account_disabled", "Account disabled", "Ask an admin to re-enable your account.")
	case errors.Is(err, auth.ErrSetupDone):
		return problem(409, "setup_done", "Setup is already complete", "Sign in with the owner account instead.")
	case errors.Is(err, auth.ErrBadSetupToken):
		return problem(403, "bad_setup_token", "Setup link not valid", err.Error())
	case errors.Is(err, auth.ErrWeakPassword):
		return problem(422, "weak_password", "Choose another password", sentence(strings.TrimPrefix(err.Error(), auth.ErrWeakPassword.Error()+": ")))
	case errors.Is(err, auth.ErrPasswordLink):
		return problem(404, "password_link_gone", "This link does not work", "It was used, it ran out, it was withdrawn, or a newer one took its place. Ask for a new one, and check that you copied all of it.")
	case errors.Is(err, auth.ErrSignInAgain):
		return problem(403, "sign_in_again", "Sign in once more first", "You have no password here yet, and setting one takes a fresh sign-in. Sign in with your provider again, then set it within auth.password.first_within.")
	case errors.Is(err, auth.ErrBrowserOnly):
		return problem(403, "browser_only", "Set your first password in the browser", "You have none yet that could be asked for here, and a token does not prove that it is you. Open Team → Linked accounts and choose Set a password.")
	case errors.Is(err, auth.ErrBadExpiry):
		return problem(422, "invalid", "Not accepted", err.Error())
	case errors.Is(err, authz.ErrForbidden):
		return problem(403, "forbidden", "Not allowed", err.Error())
	case errors.Is(err, store.ErrNotFound), errors.Is(err, component.ErrNotFound):
		return problem(404, "not_found", "Not found", err.Error())
	case errors.Is(err, store.ErrConflict):
		return problem(409, "conflict", "Conflict", err.Error())
	case errors.As(err, &cfe):
		p := problem(422, "invalid", "Not valid", err.Error())
		p.Errors = cfe.fields
		return p
	case errors.Is(err, store.ErrInvalid):
		return problem(422, "invalid", "Not valid", err.Error())
	case errors.Is(err, context.Canceled):
		return problem(499, "cancelled", "Request cancelled", "The client went away.")
	case errors.Is(err, context.DeadlineExceeded):
		return problem(504, "timeout", "Timed out", "The operation took too long. Try again.")
	}
	s.log.Error("request failed", "err", err)
	p := problem(500, "internal", "Internal error", "Something went wrong on the server. It has been logged.")
	p.Hint = fixes.Explain(err.Error()) // the cause, not the raw error (it may hold internals)
	return p
}

// confirmRequired answers 428 with instructions an agent or script can follow.
func confirmRequired(what, how string) error {
	return problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
		what+" cannot be undone. Repeat the request with "+how+" to confirm.")
}

// writeProblem writes a problem outside Huma (middleware).
func writeProblem(w http.ResponseWriter, status int, code, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	// Headers are sent; a failed body write has nowhere to go.
	_, _ = fmt.Fprintf(w, `{"type":%q,"title":%q,"status":%d,"detail":%q,"code":%q}`, "urn:kild:problem:"+code, title, status, detail, code)
}

// ---- ETags ----

func etag(v string) string { return `"` + v + `"` }

// ifMatch checks an If-Match header against the current ETag value.
func ifMatch(header, current string) error {
	if header == "" || header == "*" {
		return nil
	}
	for _, part := range strings.Split(header, ",") {
		v := strings.TrimSpace(part)
		v = strings.TrimPrefix(v, "W/")
		if strings.Trim(v, `"`) == current {
			return nil
		}
	}
	return problem(http.StatusPreconditionFailed, "precondition_failed", "Changed since you loaded it",
		fmt.Sprintf("The current version is %s. Reload, reapply your change and send If-Match: %s.", etag(current), etag(current)))
}

func versionTag(t time.Time) string { return fmt.Sprintf("t%d", t.UnixMilli()) }
