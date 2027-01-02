# Roadmap

Five phases. Each ends with something a person can use, and has exit criteria that are tests, not opinions. No dates are given: the order and the exit criteria are the plan.

The scope is very large. The research found that sprawl is what stalled the most ambitious comparable project, so the rule is: **a phase is not started until the previous phase's exit criteria pass**, and nothing from a later phase is pulled forward unless it unblocks the current one.

**Second waves.** The owner adopted about forty extra features ([17-adopted-features.md](17-adopted-features.md)). They are grouped into a second wave per phase, tagged `P2b`, `P3b` and `P4b`. A second wave starts only after its phase's exit criteria pass, its items are independent of each other, and none of them is an exit criterion. The next phase may start while a second wave is still being finished, as long as the items left do not block it.

## Phase 0: Foundations

The parts everything else is tested against.

| Area | Deliverables |
|---|---|
| Repository | Layout, toolchain (mise, just, buf), CI on Linux and Windows, release skeleton |
| Contracts | `component.v1` and first versions of `container`, `network`, `ingress`, `builder`, `buildcache`, `source`, `telemetry` |
| Component host | Process mode, handshake, supervision, config validation, capability negotiation |
| Go SDK | Handshake, health, typed config, schema linter |
| Fake components | One in-memory implementation per contract |
| Conformance kit | `kild conformance`, with scenarios for each contract above |
| Store | The store interface and its test suite; SQLite; migrations; the environment-document revision chain; the event log; the job table and Kild's own job runner |
| Auth and permissions | Local accounts, sessions, the setup token, workspaces, project roles, `can()` |
| API | Huma skeleton, OpenAPI output, generated TypeScript client, the event stream |
| UI shell | Design tokens and fonts, top bar, routing, command palette, context-menu system, the schema-driven form renderer, deep links; a canvas driven by fake components with sparklines, wire physics and hover bubble, volume tabs and the floating bar ([18-ui-design.md](18-ui-design.md)) |
| Dev mode | `kild dev` |

**Exit criteria**

- On Windows with no Linux, `kild dev` runs the server and UI; a user can sign in, create a project, add a fake service, stage and apply a change, and watch status update live on the canvas.
- Every fake component passes its conformance suite.
- A component instance can be created, configured through a generated form, crash, and be restarted by the supervisor with the UI showing each state.
- CI is green on both platforms and fails when the generated client or a contract drifts.

## Phase 1: Golden path on a single node

One stack that works end to end with zero configuration.

| Area | Deliverables |
|---|---|
| Agent | The privileged process and its protocol, run on the same host |
| Runtime | Host image service; `c/container`; `v/dir`; the `architecture` field with native placement, on amd64 and arm64 hosts |
| Network | `net/bridge`, internal DNS, isolation rules; `e/direct` with the core deny rules |
| Ingress | Built-in Caddy router; `n/regular`; automatic certificates; automatic domains |
| Build | BuildKit pool; `b/dockerfile`; `b/railpack`; `bc/local`, `bc/none`; embedded registry |
| Sources | `g/github` with the manifest flow, webhooks and polling; `g/upload`; deploy from an image |
| Deploy engine | The state machine, health-gated cutover, overlap and drain, restart policy, rollback, resource limits, custom start command, healthchecks |
| Platform | Variables engine with references, shared, sealed and suggested variables; staged changes; activity feed |
| Observability | Log capture and live tail, cgroup metrics, HTTP logs; `o/victoria` for logs and metrics; per-wire traffic counters in `net/bridge` for the hover bubble |
| UI | Canvas with live data, service panel (deployments, variables, metrics, settings), deployment pages with logs and diff, metrics page with the basic log explorer, icon picker, deploy-from-anything, setup wizard, doctor page |
| CLI | `login`, `link`, `up`, `logs`, `run`, `variables`, `status`, `doctor` |
| Install | Install script, systemd units, on-demand helper downloads |

**Exit criteria**

- On a fresh Ubuntu server: install, finish the wizard, paste a GitHub URL, and have a live HTTPS URL in under five minutes.
- A push redeploys with no dropped requests under a load test.
- Rollback to the previous deployment works without a rebuild.
- Killing the server at every step of a deployment and restarting it always converges to the right state.
- Restarting or upgrading the server, the agent and `c/container` never stops a running workload.
- A second build of an unchanged repository is served from cache.
- The hostile-Compose corpus produces no privileged workload.
- `c/container`, `net/bridge`, both builders and both caches pass conformance.

## Phase 2: Railway parity

| Area | Deliverables |
|---|---|
| Environments | Duplicate, sync, protection; PR environments; watch paths; root directory; wait for CI |
| Teams | Component grants, quotas, invites, single sign-on, audit log |
| Data | Database templates for the first-class engines with quick add; explorer; pooling toggle; extensions panel; template format, gallery and Compose import |
| Storage | The S3 gateway; `s/local`, `s/s3`, `s/r2`; `v/btrfs`, `v/zfs` with snapshots |
| Backups | Volume and database backups, schedules, staged restore, restore tests; instance export, import and disaster recovery |
| Runtime features | File mounts for config files; serverless mode with the activator; cron jobs; pre-deploy command; replicas on one node with internal load balancing; TCP and UDP ports; `c/docker` for existing Docker or Podman daemons (D49) |
| Access | Web terminal (enables the Shell tab); file browser for services and volumes; SSH gateway with port forwarding and file copy |
| Build | `b/gh`; `bc/registry`, `bc/s3`; cache usage screen; pull-through registry cache; image auto-update |
| API surface | Token types including federation; signed webhooks; notifications; infrastructure as code with plan, apply and pull |
| Observability | Traces; the OTLP receiver and injected variables; exporters; dashboards; monitors and alerts |
| Operations | One-click self-update with rollback; release channels; Postgres and MariaDB as system database options, with export and import between engines |
| Docs | The public docs site |

**Exit criteria**

- A parity checklist built from [11-platform-core.md](11-platform-core.md) passes as end-to-end tests.
- A pull request creates a preview with its own URL and removes it on merge; a fork pull request waits for approval and gets no secrets.
- The store test suite passes on SQLite, Postgres and MariaDB, and an instance is moved from each engine to each other one by export and import.
- A Postgres template is deployed, wired to a service by drawing one edge, backed up, and restored into a different environment.
- A repository using `b/gh` deploys the executable from its workflow's artifact, and a failed workflow produces a skipped deployment.
- `kild plan` reports no changes immediately after `kild pull`, for every example project.
- An upgrade from every earlier release succeeds, and a forced failure rolls back cleanly.
- An instance is restored onto a fresh host from an export.

### Second wave (P2b)

| Area | Features |
|---|---|
| Deploying | Approvals and freeze windows; approve from GitHub with the single PR comment; scheduled deploys; service dependencies; the update engine for image tags and templates; shared files and live reload for file mounts |
| Environments | Database branching; environment history (view and restore configuration); lifetimes; sleep schedules |
| Networking | Router rules (block, redirect, respond, rewrite, headers, caching, route); bring your own certificate; custom error and maintenance pages |
| Operations | Cron monitoring; memory pressure policy; OOM kill threshold (soft memory limit with a separate kill line) |
| Canvas | Architecture export; notes |
| UI | Light and high-contrast themes |

## Phase 3: Breadth, functions and AI

| Area | Deliverables |
|---|---|
| Ingress | `n/cf`, `n/ts`; router templates `n/nginx`, `n/traefik`, `n/envoy` |
| Egress | Allow-lists and accounting in the core; `e/gateway`; `e/ts` |
| Runtime | `c/gvisor` with checkpoint and restore; `v/nfs`; architecture choice with emulation on `c/container` and in builds |
| Sources and storage | `g/gitlab`, `g/gitea`, `g/git`; `s/hf`; `b/nixpacks` |
| Functions | `f/oci`; `f/source` with Node, Bun and Python presets; both isolate runners, `f/workerd` and `f/deno`; the scheduler and queue; the in-dashboard editor |
| Sandboxes | The sandbox API on `c/gvisor`; generated clients |
| AI | `ai/anthropic`, `ai/openai` (with `ai/openrouter`, `ai/gemini`, D110); the MCP server; the assistant; coding workspaces and headless tasks |
| Components | Drop-in packages; the native-library shim host; the TypeScript SDK; published support tiers |
| Other | Platform feature flags; the Sandboxes tab enabled; imports from Railway, then Heroku and CapRover; an instance status page |

**Exit criteria**

- A service is reachable through Cloudflare Tunnel and through Tailscale with no public port open on the host.
- A project's outbound traffic leaves from a gateway's address, verified from outside.
- A function written in the dashboard responds to an HTTP request, a schedule and a queue message.
- A sandbox is created, runs a command, is paused, resumed and snapshotted on a host without KVM.
- The assistant, asked to add a database to a project, produces a changeset the user can review, and cannot apply it itself.
- A headless coding task opens a pull request whose preview environment deploys.
- A component dropped into the folder as a package loads, and one built as a native library loads through the shim host; crashing either leaves the platform running.
- The same function deploys on `f/workerd` and on `f/deno`.
- On an amd64 host with emulation enabled, a project set to arm64 builds and runs, and is labelled as emulated.

### Second wave (P3b)

| Area | Features |
|---|---|
| Deploying | Blue-green and canary releases; base image watch |
| Access | Access policies per service; `kild connect`; temporary share links; firewall and rate limits, with the challenge and rate-limit actions for router rules; challenges through a Cap instance; `dns/*` |
| Insight | Router analytics; right-sizing; uptime checks and status pages; saved queries and log-based metrics; capacity planner |
| Security | Image vulnerability scan; secret rotation |
| Build | Tool caches; `b/gl`, `b/fj` |
| Developer tools | Dev workspaces; inbound webhook inspector; `chat/*` with Discord and Slack |
| Resources | Static sites; queues (`q/*`) and key-value stores (`kv/*`) |
| Templates | The bundled template browser; generate a template from a project |

### KV and queue connection strings (P3c)

Built 2026-12-22 (D314 to D323), except the exit checks with real clients, which were not run (tests use recorded requests, and go-redis). Plan: [32-kv-queue-compat-plan.md](32-kv-queue-compat-plan.md).

| Area | Deliverables |
|---|---|
| KV | An optional Redis connection string per KV resource: a RESP2/RESP3 front for strings, TTL, counters, `SCAN` and keyspace notifications, on the environment network, with per-resource keys |
| Queues | An optional SQS-compatible endpoint per queue resource (JSON and query protocols, SigV4), mapped onto publish, pull, ack, extend and stats |
| Reach | Always on the environment network; reachable from outside only with an opt-in toggle, over TLS, with a key and allowed addresses (D317) |
| Web | The Connection string section (toggles, keys, supported commands, client snippets) and **Copy connection string** in the card context menus |

**Exit criteria**

- redis-py, ioredis and go-redis use a `kv/builtin` resource and a `kv/redis` resource as a cache with TTLs and a rate limiter, from a service wired on the canvas, and an unsupported command gets an error naming it.
- boto3, the AWS SDK for JavaScript v3 and Celery's SQS transport send, receive, extend and delete messages on a `q/builtin` queue, and a message that is never deleted reaches the dead letters after its last attempt.
- Revoking a key closes its open connections within a second; turning the connection string off removes the variables in the same staged change.

## Phase 4: Isolation and scale

Build plan: [33-p4-build.md](33-p4-build.md). No machines are rented for the exit checks (owner, 2026-12-21): they are proven in CI, and the plan lists what stays unproven on real hardware.

| Area | Deliverables |
|---|---|
| MicroVMs | `c/microvm` with the Rust guest init and `v/image` (built 2026-12-22, D357, and green in CI with real VMs on amd64); sandboxes that start from a saved VM, pause with their memory, and a warm pool; builds inside a microVM as an option (both built 2026-12-23, D359, with real VMs in CI on amd64; the time on a machine of its own is not measured) |
| Multi-node | Agent join (built 2026-12-22, D350: sandboxes, coding tasks and dev boxes run on other nodes; green in CI; dev boxes there have their editor, ports and Dockerfile builds since D371; over TCP or, where no port is open, over HTTP through the dashboard's own address, as an admin picks, built 2026-12-29, D425 and D426; over Tailscale, built 2026-12-30, D463, with a command that signs its machine in and a port on the tailnet alone, 2026-12-31, D464 and D465), the WireGuard mesh and registry access for other nodes (built 2026-12-22, D353; green in CI with real packets), placement: replicas across nodes and regions, routers on several nodes, moving volumes, lost nodes (built 2026-12-22, D356; green in CI on two machines) |
| Databases | Postgres high availability and conversion (built 2026-12-22, D360); point-in-time recovery (built 2026-12-22, D351; green in CI against real Postgres 13 and 19); guided major upgrades (built 2026-12-22, D364; green in CI on real images from Postgres 12 to 19) |
| More components | `f/wasm` (WASM functions, phases W0 to W5 below, D123: built); the remaining `f/source` presets (Go, Rust, PHP, Ruby, Java, .NET: built 2026-12-22, D361; their CI job has not run yet) |
| Ecosystem | The component index (built 2026-12-22, D362; Kild's own index and its keys are the owner's to make), signing and trust tiers; WASM components (built 2026-12-23, D367); component SDKs for Rust and Python (built 2026-12-22, D366; their CI workflow has not run yet and nothing is published) |
| AI | Automations: trigger, prompt and workspace template (built 2026-12-22, D354; not run with a real model yet) |
| IaC | The project file in TypeScript, `.kild/project.ts` (built 2026-12-22, D352) |

**Exit criteria**

- A service's replicas run on two nodes and keep serving when one node (any but the server's) is powered off.
- A container and a microVM in one environment reach each other by name.
- A Postgres cluster on two nodes, with a third machine that only votes, fails over by itself; with exactly two machines a Promote button does it; and a single-node cluster is labelled as process-level only.
- A sandbox resumes from a snapshot in well under a second on a warm node.
- A third-party signed component installs from the index, and an unsigned one is refused without the admin setting.
- With an arm64 node joined to an amd64 instance, an arm64 project is placed on it natively.
- A Rust, a Go, a JavaScript and a Python WASM function each answer an HTTP request, a schedule and a queue message on `f/wasm`, on amd64 and on arm64.

### WASM functions (`f/wasm`, D123)

Part of P4. The phases run in order; W1 to W3 can overlap once W0 is in. The design is in [10-functions-sandboxes-ai.md](10-functions-sandboxes-ai.md#wasm-functions-fwasm-p4-d123).

W0 and W1 built 2026-12-22 (D334 to D342), run in CI only: the sandbox and its tests, the unix socket, requests bound to a gateway's tunnel, the static musl programs and the workflow `.github/workflows/f-wasm.yml` that proves them on amd64 and arm64. `f-wasm` has releases of its own since 2026-12-23 (`f-wasm-v…`), which a server downloads by itself.

| Phase | Scope |
|---|---|
| **W0: contract** | Built. Binary function files landed with D121's follow-up (`encoding: base64`). An artifact reference (OCI digest) in `function.v1` `Manifest` and in the deployment snapshot (D335). New Capabilities: languages, `wasi-http@0.2` and `@0.3`, artifacts, `http_stream`, `egress_policy`. The streaming path: the runner serves HTTP on a unix socket, and the core passes calls to it with signed invocation headers (D337). Every setting of the runner is in the component's JSON Schema (Settings → Components → f/wasm), and the core's are `functions.stream.*` and `functions.artifact.max_bytes` |
| **W1: runner** | Built, not yet run on Linux. The Rust `f-wasm` process, one per node: Wasmtime pinned to an LTS, Cranelift, `wasi:http` incoming handler for WASI 0.2 and 0.3 (0.3 is off by default, `wasi03`), a fresh instance per request (pooling allocator, copy-on-write heaps, `InstancePre`), epoch timeouts, memory limits, the compile cache, logs, environment variables and `wasi:config`, outbound `wasi:http` checked against the egress policy and routed through `e/gateway`, the trigger token, restart survival. No privileges, seccomp and Landlock, as Kild's own user (D338). Sources: upload a `.wasm`, an OCI reference, a Git file, and a build's output (D340). Conformance tests like the other runners. CI builds amd64 and arm64 |
| **W2: Kild world and limits** | Built (D355), W2's own tests not yet run on Linux. `kild:function` with typed `scheduled()` and `queue()` exports. Optional fuel per function (a second engine). Opt-in warm instance reuse. Pool back-pressure and the 503 with its setting. Long timeouts as an opt-in per function, up to 30 minutes (the default stays 30 s; `functions.invoke.max_timeout` moves to 30 minutes), with the queue visibility timeout extended while a long batch runs. gVisor around the runner (the component's setting `gvisor`), by itself on arm64 when it is installed. `functions.wasm.allow_precompiled` (dangerous, empty): the digests of the precompiled files an admin trusts |
| **W3: Kild services** | Built (D358), W3's own tests not yet run on Linux. A token minted per function, scoped to the resources connected on the canvas, short-lived and handed over through `wasi:config` and `KILD_TOKEN`. Kild's data API (KV, queues, buckets, SQL) is always reachable at `http://kild.internal`, and nothing else of the server is. A function-facing SQL-over-HTTP endpoint for Postgres, MySQL and MariaDB: built, reviewed and off; the owner turns it on after reading [34-function-services-security.md](34-function-services-security.md). Starters show KV, bucket, queue and SQL calls in each language, on the function's page |
| **W4: languages and editor** | Built (D363), its CI job (`languages` in `f-wasm.yml`) is green on x64 and arm64. Presets for Rust, Go, JavaScript, TypeScript and Python on the existing builders, used by deployments, by a Git source without a `.wasm` file, by the editor's compile (Code tab and VS Code, D122) and by `kild function <name> compile`. A button per language gets that language's toolchain, with progress and errors, and the compile runs inside the builder, never on the host. Components as OCI artifacts in Kild's registry. The read-only panel of imports and exports, and refusing a component with an import the runner lacks |
| **W5: Spin apps, shared cache, components** | Built (D367). Importing Spin apps (`spin.toml`: components, routes, schedules, variables, key-value stores, databases) after a preview, with Spin's own interfaces for variables, key-value and Postgres in the runner; the Postgres one needs `dataapi.sql.enabled`. One signed compile cache for several runners: it starts to count when functions run on nodes, or with a second `f/wasm` instance. The run mode `wasm` for Kild components on the same host crate ([04-component-system.md](04-component-system.md#webassembly-built-d367)) |

**Exit criteria**

- The four launch languages each deploy from the dashboard editor, from Build output and from an uploaded `.wasm`, and answer HTTP, a schedule and a queue message (W4).
- A component exporting `kild:function` gets typed schedule and queue calls; one without it gets them as HTTP POSTs (W2). Built and tested on Windows.
- A request to a host outside the egress allow-list is refused with a message that names the policy; with egress through a gateway, an outbound call leaves from the gateway's address (W1). Built: the refusal is tested; the gateway needs a run on a real server.
- A guest in an infinite loop stops at its timeout, and one over its memory limit fails with a message naming the setting, while other functions on the node keep serving (W1). Built and tested on Windows; not yet run on Linux.
- A response streams to the client before the function finishes (W0). Built and tested on Windows over loopback; the unix socket is not yet run.
- A function reads a KV value and writes a bucket object through the Kild API with its injected token, and the same token is refused outside its scopes (W3). Built and tested on Windows with a stand-in for the runner; the real runner's run is the parity test `TestFunctionsWasmServices`.
- A `.cwasm` upload is refused until the dangerous setting is on (W2). Built and tested: the setting names single files by digest.
- Rolling back restores the earlier artifact by digest, with no rebuild. Built and tested, while the version is among the newest `registry.retention.keep` of its function.

### kild-tcp-over-http (P4x)

Built 2026-12-22 (D324 to D330), in parallel with P3c and P4; not yet tried on a real instance. UDP came on 2027-01-02 (D508, D509). Design, protocol and edge cases: [31-tcp-over-http-plan.md](31-tcp-over-http-plan.md).

| Area | Deliverables |
|---|---|
| Server | A generated address per forwarded TCP port (a subdomain with wildcard DNS, else a path on the instance address), one WebSocket per TCP connection, the service's access policy on the upgrade, accounting and limits as settings |
| Client | `kild-tcp`, a small Rust program: a CLI and an `fltk` GUI that open saved addresses as `localhost` ports, with browser sign-in for protected services |
| Web | **Make an HTTP address** next to each TCP and UDP port, with the command, the download and the addresses already made |

**Exit criteria**

- A Postgres port behind a protected service is opened from a laptop that can only reach HTTPS through a corporate proxy, with `kild-tcp <address>`, and a SQL client connects to `localhost:5432`.
- Revoking the address or changing the access policy closes open connections at once.


### Second wave (P4b)

Build plan: [36-p4b-build.md](36-p4b-build.md): thirteen packages in three waves, with the questions only the owner can answer. Like P4, it is proven by tests and CI; what needs a GPU or a riscv64 machine is listed there as never run.

| Area | Features |
|---|---|
| Environments | Time travel including volumes and databases |
| Insight | Error grouping (built, D375); fleet view |
| Resources | GPU on the backends that support it; durable workflows |
| Architectures | riscv64 workloads; Kild on a riscv64 host (experimental); one machine builds for another, also for another processor |
| System database | CouchDB (experimental), with its published list of limits |
| IaC | Terraform provider; Pulumi through the bridge |

### More backends (P4c)

Moved out of P4 by the owner on 2026-12-21; nothing was cut. Built after P4b. The briefs are in [33-p4-build.md](33-p4-build.md).

| Area | Features |
|---|---|
| Kubernetes | `c/kubernetes` with `v/csi`: a cluster as one target, in a package of its own. Built (D365) |
| Virtual machines | `c/kvm` through Incus, and emulation on it; the screen of a machine in the browser (Open display, D396) |
| Building | `kild buildmachine`: any computer builds for the instance, while the command runs or as a service (D397). After `buildnodes` (D391) |
| Outgoing traffic | `e/cf`: Cloudflare Mesh private routes. Not built: by Cloudflare's documentation a Mesh takes the host's DNS too, so the host's client cannot be limited to private ranges (checked 2026-12-23, D369). Other ways wait for the owner |
| Isolation | PVM as an experimental option: microVMs on hosts without KVM. It needs a patched host kernel |

## Risks

| Risk | Mitigation |
|---|---|
| Scope sprawl | The phase gate above; a small golden path before any breadth |
| Forty adopted features crowd out the core | The second-wave rule: none is an exit criterion, each is independent, each can be cut or moved without touching the core |
| Three SQL dialects plus CouchDB slow every schema change | One store interface and one test suite; JSON columns never queried; CouchDB last, experimental, and allowed to lag |
| Emulated workloads fail in ways native ones do not | Emulation is off by default, labelled in the UI, and health timeouts are scaled; support is stated as best effort |
| The number of component combinations nobody tests | Conformance per component, published support tiers per combination, capability validation before deploy |
| The lowest-common-denominator contract hides backend features | Typed capabilities plus a namespaced `runtimeHints` escape hatch |
| A backend restart stops workloads | Reattach is a conformance requirement from P0 |
| Upgrades break installs | Expand-then-contract migrations, automatic rollback, upgrade tests from every release |
| Contract churn after third parties exist | Contracts are marked unstable until the end of P2, then versioned with the two-major promise |
| The default telemetry store is too heavy for small servers | Measure in P1; keep a lighter mode as fallback |
| Host firewalls and Docker interfere with networking | The wizard and doctor page detect and explain |
| No KVM on the user's server | `c/gvisor` covers isolation and sandboxes without it |
| The guest kernel and runtimes need constant patching | Pinned versions per release and a fast patch channel |
| Windows-only development hides Linux bugs | Linux CI on every commit; loop 2 in WSL2 |
| Facts quoted from research turn out wrong | The verification list in [01-decisions.md](01-decisions.md), checked at the start of the phase that depends on each |
