package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/live"
	"github.com/oxums/kild/core/store"
)

func (s *Server) register() {
	s.registerAuth()
	s.registerPasswords()
	s.registerSecrets()
	s.registerProjects()
	s.registerTree() // GET /v1/tree for kild list (ops_tree.go)
	s.registerEnvs()
	s.registerVarCatalog()
	s.registerDeploy()
	s.registerBuild()
	s.registerSources()        // GitHub App status, repository picker, connect your account (ops_sources.go)
	s.registerSourcesForge()   // GitLab/Gitea OAuth sign-in, g/git deploy keys (ops_sources_forge.go)
	s.registerGitHubURLs()     // the addresses forges call back and deliver webhooks on (ops_github_urls.go)
	s.registerEnvsCopy()       // duplicate and sync environments (ops_envs_copy.go)
	s.registerEnvsProtection() // change requests for protected environments (ops_envs_protection.go)
	s.registerPreviews()       // PR environments (ops_previews.go); after registerBuild
	s.registerGates()          // deploy gates (ops_gates.go); after registerPreviews
	s.registerRelease()        // blue-green and canary releases (ops_release.go, D196)
	s.registerScan()           // image scanning (ops_scan.go); after registerGates
	s.registerAnalytics()      // router analytics (ops_analytics.go, D202)
	s.registerQueueResources() // queue resources and the data API, in analytics' project data files (ops_queues.go, D207)
	s.registerIssues()         // errors in the logs, grouped, in analytics' project data files (ops_issues.go, D375)
	s.registerInspector()      // the webhook inspector, in analytics' project data files (ops_inspector.go, D210)
	s.registerLogs()
	s.registerConfig()
	s.registerBuildLimits()
	s.registerComponents()
	s.registerDomains()
	s.registerDoctor()
	s.registerSetupComponents()
	s.registerRuntime()
	s.registerTokens()
	s.registerWebhooks()
	s.registerNotify()
	s.registerRegistryLogins() // logins for container registries (ops_registry_logins.go, D372)
	s.registerImagePlatforms() // what an image has builds for (ops_image_platforms.go, D378)
	s.registerIaC()
	s.registerIaCTypes()
	s.registerIaCResources() // one resource by its key, for Terraform (ops_iac_resource.go, D376)
	s.registerTemplates()
	s.registerTemplateHub()    // the hub page and workspace templates (ops_templates_hub.go, D287, D288)
	s.registerTemplateExport() // Save as template (ops_templates_export.go, D289)
	s.registerImports()        // Railway, Heroku, CapRover imports (ops_imports.go)
	s.registerStatusPage()     // public status page and incidents (ops_status.go)
	s.registerDatabase()
	s.registerDatabaseImage() // ops_db_image.go: image switches and type changes (D113)
	s.registerBackends()      // ops_backends.go: the container backend a resource runs on (D136)
	s.registerTeam()
	s.registerSSO()
	s.registerAudit()
	s.registerShell()           // web terminal (ops_shell.go)
	s.registerTermShare()       // guests in a terminal (ops_termshare.go, D402)
	s.registerResourceExec()    // one command in a replica, no terminal (ops_exec.go, D158)
	s.registerFS()              // file browser (ops_fs.go)
	s.registerSuperuser()       // superuser setup links and logins (ops_superuser.go)
	s.registerBulk()            // bulk actions (ops_shell_bulk.go)
	s.registerInstanceExports() // instance export/import (ops_backup_instance.go)
	s.registerBackups()         // volume and database backups, restores (ops_backup.go)
	s.registerPITR()            // point-in-time recovery (ops_pitr.go, D351)
	s.registerPGUpgrade()       // Postgres major version upgrades (ops_pg_upgrade.go, D364)
	s.registerPGHA()            // Postgres high availability (ops_pgha.go, D360)
	s.registerCache()           // build cache usage, pull-through cache, image updates (ops_cache.go)
	s.registerImages()          // the node's pulled images: disk use, prune unused (ops_images.go)
	s.registerTraces()          // traces, telemetry queries, OTLP variables (ops_traces.go)
	s.registerQuery()           // kQL, the query language: run, check, schema (ops_query.go, D155)
	s.registerQueryWriter()     // the spark button: a query from plain words (ops_query_ai.go, D166)
	s.registerMonitors()        // monitors and alerts (ops_monitors.go)
	s.registerDashboards()      // dashboards (ops_monitors_dashboards.go)
	s.registerQueries()         // saved queries and log-based metrics (ops_queries.go, D213); after registerDashboards
	s.registerBuckets()         // buckets, objects, keys (ops_buckets.go)
	s.registerSnapshots()       // volume snapshots (ops_snapshots.go)
	s.registerEnvLife()         // envlife: branching, history, lifetimes, sleep schedules (ops_envs_life_init.go)
	s.registerTimeTravel()      // points in time, and going back to one (ops_timetravel.go, D379); after registerPITR and registerQueueResources
	s.registerRouter()          // router rules, pages, maintenance, certificates (ops_router.go, ops_certs.go)
	s.registerDNS()             // DNS providers: zones, records, repair, drift (ops_dns.go, D201)
	s.registerChat()            // chat operations: interactions, links, subscriptions (ops_chat.go, D209); after registerNotify
	s.registerSvcAccess()       // access policies and share links (ops_access.go, ops_share.go, D199); after registerRouter
	s.registerTCPAddresses()    // TCP ports over HTTPS (ops_tcphttp.go, D324); after registerSvcAccess
	s.registerRotation()        // secret rotation (ops_rotation.go, D205)
	s.registerInsight()         // right-sizing and capacity (ops_insight.go, D214)
	s.registerEgress()          // egress policy, address check, accounting (ops_egress.go, D89)
	s.registerStatic()          // static sites: uploads, rollback, files (ops_static.go, D208)
	s.registerConnect()         // kild connect: ports sessions, tunnel peers, devices (ops_connect.go, D211)
	s.registerFunctions()       // functions: editor, HTTP triggers, invocations (ops_functions.go)
	s.registerWorkflows()       // durable workflows, over all of these (ops_workflows.go, D380)
	s.registerFunctionEditor()  // VS Code editor, working copies, development tests, function agent (ops_function_editor.go, D122)
	s.registerQueues()          // message queues (ops_queue.go)
	s.registerIngress()         // Cloudflare Tunnel and Tailscale exposures (ops_ingress.go, D88)
	s.registerPublishing()      // where generated names are made and published (ops_publishing.go, D126)
	s.registerPorts()           // public TCP/UDP port states and the connection test (ops_ports.go, D98)
	s.registerNodes()           // other machines (ops_nodes.go, D350)
	s.registerMesh()            // the network between them (ops_mesh.go, D353)
	s.registerBuildElsewhere()  // one build on a machine somebody picked (ops_build_elsewhere.go, D495)
	s.registerBuildLists()      // which machines build (ops_build_lists.go, D493)
	s.registerPlacement()       // which machine a service runs on (ops_placement.go, D356)
	s.registerNodeMatch()       // which nodes have what something needs (ops_node_match.go, D514)
	s.registerGPUs()            // GPUs for services (ops_gpu.go, D381)
	s.registerSandboxes()       // sandboxes on c/gvisor (ops_sandbox.go, D90)
	s.registerSandboxMetrics()  // a sandbox's metric history (ops_sandbox_metrics.go)
	s.registerRunops()          // cron monitoring, memory policy (ops_cronmon.go, ops_memory.go)
	s.registerNotes()           // canvas notes (ops_notes.go)
	s.registerGroups()          // canvas groups (ops_groups.go, D152)
	s.registerPackages()        // drop-in component packages (ops_packages.go, D99)
	s.registerIndex()           // the component index (ops_index.go, D362)
	s.registerFlags()           // platform feature flags (ops_flags.go, D100)
	s.registerAI()              // model providers, assistant, coding tasks, MCP (ops_ai.go); after registerSandboxes
	s.registerAutomations()     // automations: triggers that start coding tasks (ops_automations.go, D354); after registerAI
	s.registerDevboxes()        // dev boxes (ops_devboxes.go, D212); after registerSandboxes and registerBuild
	s.registerFixes()           // known failures and their fixes (ops_fixes.go, D146)
	s.registerFixChecks()       // the commands of a fix that Kild runs itself, and pasted output (ops_fix_checks.go, D399)
	s.registerFixSuggestions()  // what a model suggests for a failed deployment (ops_fix_suggest.go, D399)
	s.registerDocs()            // documentation search for the assistant and MCP (ops_docs.go)
	s.registerEvents()
	s.registerUpdate()
	s.registerPeers()    // other instances, and what they may ask here (ops_peers.go, D377)
	s.registerPeerAuth() // one sign-in for several of them (ops_peerauth.go, D388)
	s.registerLive()
	s.registerWeb()
}

func (s *Server) registerEvents() {
	type eventsIn struct {
		Topic []string `query:"topic" required:"true" doc:"Topics to read (repeat or comma-separate). \"user\" is your own topic."`
		After uint64   `query:"after" doc:"Only events with seq greater than this."`
		Limit int      `query:"limit" minimum:"0" maximum:"100000"`
	}
	type eventsOut struct {
		Body struct {
			Items  []domain.Event `json:"items" doc:"Oldest first."`
			Next   uint64         `json:"next,omitempty" doc:"Pass as after for the next page; absent on the last page."`
			Denied []string       `json:"denied,omitempty" doc:"Topics you may not read."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-events", Method: http.MethodGet, Path: "/v1/events", Tags: []string{"Live"},
		Summary: "Event history", Description: "Logged events of the given topics, oldest first (the same events the live socket delivers). Retention: events.retention.*."},
		func(ctx context.Context, in *eventsIn) (*eventsOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &eventsOut{}
			var topics []string
			for _, t := range splitList(in.Topic) {
				mapped := t
				if t == "user" {
					mapped = domain.TopicUser(p.User.ID)
				}
				if s.Authz.Topic(ctx, p, mapped) {
					topics = append(topics, mapped)
				} else {
					out.Body.Denied = append(out.Body.Denied, t)
				}
			}
			out.Body.Items = []domain.Event{}
			if len(topics) == 0 {
				return out, nil
			}
			limit := store.Limit(s.cfg, store.Page{Limit: in.Limit})
			evs, err := s.st.EventsAfter(ctx, in.After, topics, limit+1)
			if err != nil {
				return nil, s.fail(err)
			}
			if len(evs) > limit {
				evs = evs[:limit]
				out.Body.Next = evs[len(evs)-1].Seq
			}
			for i := range evs {
				if s.Authz.Event(ctx, p, &evs[i]) {
					out.Body.Items = append(out.Body.Items, evs[i])
				}
			}
			return out, nil
		})
}

func splitList(in []string) []string {
	var out []string
	for _, v := range in {
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				out = append(out, t)
			}
		}
	}
	return out
}

// registerLive mounts the hub and documents its endpoints in the OpenAPI spec.
func (s *Server) registerLive() {
	s.mux.HandleFunc("GET /v1/live", s.Hub.ServeWS)
	s.mux.HandleFunc("GET /v1/live/stream", s.Hub.ServeStream)
	oapi := s.api.OpenAPI()
	oapi.AddOperation(&huma.Operation{OperationID: "live-socket", Method: http.MethodGet, Path: "/v1/live", Tags: []string{"Live"},
		Summary: "Live data WebSocket",
		Description: "Upgrade to a WebSocket carrying binary protobuf frames (kild.live.v1 ClientFrame / ServerFrame, see proto/kild/live/v1/live.proto). " +
			"The server sends Hello; the client sends Subscribe{topics, from_seq} and gets an Ack (denied topics listed; for from_seq 0, the head_seq to resume from after a drop), then Batch frames per flush tick. " +
			"Ping every Hello.heartbeat_ms. Resync means refetch over REST and resubscribe from head_seq; Goodbye carries the reason and retry_after_ms.",
		Responses: map[string]*huma.Response{"101": {Description: "Switching protocols"}, "401": {Description: "Not signed in"}}})
	oapi.AddOperation(&huma.Operation{OperationID: "live-stream", Method: http.MethodGet, Path: "/v1/live/stream", Tags: []string{"Live"},
		Summary: "Live data as an HTTP stream",
		Description: "The same events as the WebSocket for the given topics. `Accept: application/x-protobuf`: ServerFrame messages, each prefixed by a 4-byte big-endian length. " +
			"`Accept: text/event-stream` (default): server-sent events with protojson bodies (an event's JSON payload is embedded as the object `payload`, not base64); resume with Last-Event-ID.",
		Parameters: []*huma.Param{
			{Name: "topic", In: "query", Required: true, Description: "Topics (repeat or comma-separate).", Schema: &huma.Schema{Type: "array", Items: &huma.Schema{Type: "string"}}},
			{Name: "fromSeq", In: "query", Description: "Resume logged topics after this seq.", Schema: &huma.Schema{Type: "integer"}},
		},
		Responses: map[string]*huma.Response{"200": {Description: "A stream", Content: map[string]*huma.MediaType{
			"text/event-stream": {Schema: &huma.Schema{Type: "string"}}, "application/x-protobuf": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}}}})

	huma.Register(s.api, huma.Operation{OperationID: "live-stats", Method: http.MethodGet, Path: "/v1/admin/live", Tags: []string{"Admin"},
		Summary: "Live hub statistics (admins)", Description: "Open sockets and streams, subscribers per topic, running samplers, slow consumers dropped."},
		func(ctx context.Context, _ *empty) (*struct{ Body live.HubStats }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body live.HubStats }{s.Hub.Stats()}, nil
		})
}

// registerWeb serves the built dashboard: files as they are, every other
// non-API path as index.html (client-side routes). Without a bundle it
// explains how to get one.
func (s *Server) registerWeb() {
	// Where a password manager looks for the page that changes a password (W3C change-password-url). It only
	// believes a server that says 404 to the ones it does not know.
	s.mux.Handle("GET /.well-known/change-password", http.RedirectHandler(accountPage+"&password=true", http.StatusFound))
	s.mux.Handle("/.well-known/", http.NotFoundHandler())
	s.mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, http.StatusNotFound, "not_found", "No such endpoint", fmt.Sprintf("%s %s is not part of the API. See /v1/docs.", r.Method, r.URL.Path))
	})
	if s.web == nil {
		s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Kild</title><body style="font:15px system-ui;max-width:36rem;margin:15vh auto;line-height:1.5">`+
				`<h1>Kild is running</h1><p>This build has no dashboard bundle. In development, run <code>just dev</code> and open the Vite server (http://localhost:5173). `+
				`For a single binary, build the web app (<code>cd web && bun run build</code>) and rebuild with <code>-tags webembed</code>.</p><p>API docs: <a href="/v1/docs">/v1/docs</a></p>`)
		})
		return
	}
	files := http.FileServerFS(s.web)
	guest := guestCSP(s.web)
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// An app on a subdomain gets the session cookie into a frame too, and could lay a page over Approve.
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if strings.EqualFold(name, "join") || strings.EqualFold(name, "reset") { // the web app's router takes any case; a guest's terminal (D402) or a new password (D435): the address holds a token, and nothing may sit on or in the page
			h := w.Header()
			h.Set("Content-Security-Policy", guest)
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Cross-Origin-Opener-Policy", "same-origin")
			h.Set("X-Robots-Tag", "noindex")
		}
		if name == "" {
			name = "index.html"
		}
		if st, err := fs.Stat(s.web, name); err != nil || st.IsDir() {
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/"
			w.Header().Set("Cache-Control", "no-cache")
			files.ServeHTTP(w, r2)
			return
		}
		if strings.HasPrefix(name, "assets/") { // Vite's content-hashed files
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		files.ServeHTTP(w, r)
	})
}

var inlineScript = regexp.MustCompile(`(?s)<script>(.*?)</script>`)

// guestCSP is the policy of the guest terminal's page: our own files only, plus
// index.html's inline script (the theme, before the first paint) by its hash.
func guestCSP(web fs.FS) string {
	scripts := "'self' 'wasm-unsafe-eval'" // the terminal's core is WebAssembly
	if b, err := fs.ReadFile(web, "index.html"); err == nil {
		for _, m := range inlineScript.FindAllSubmatch(b, -1) {
			sum := sha256.Sum256(m[1])
			scripts += " 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
		}
	}
	return "default-src 'self'; script-src " + scripts + "; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; " +
		"object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}
