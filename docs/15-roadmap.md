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

## Phase 4: Isolation and scale

| Area | Deliverables |
|---|---|
| MicroVMs | `c/microvm` with the Rust guest init; `v/image`; sandbox snapshots and warm pools; builds inside a microVM as an option |
| Multi-node | Agent join, the WireGuard mesh, placement, replicas across nodes, regions, registry access for other nodes |
| Databases | Postgres high availability and conversion; point-in-time recovery; guided major upgrades |
| More backends | `c/kvm` through Incus; `c/kubernetes` with `v/csi`; PVM as an experimental option |
| More components | `e/cf`; `f/wasm`; the remaining `f/source` presets |
| Ecosystem | The component index, signing and trust tiers; WASM components; Rust and Python SDKs |
| AI | Automations: trigger, prompt and workspace template |
| IaC | The TypeScript SDK |

**Exit criteria**

- A service's replicas run on two nodes and keep serving when one node is powered off.
- A container and a microVM in one environment reach each other by name.
- A Postgres cluster spread over two nodes fails over, and a single-node cluster is labelled as process-level only.
- A sandbox resumes from a snapshot in well under a second on a warm node.
- A third-party signed component installs from the index, and an unsigned one is refused without the admin setting.
- With an arm64 node joined to an amd64 instance, an arm64 project is placed on it natively.

### Second wave (P4b)

| Area | Features |
|---|---|
| Environments | Time travel including volumes and databases |
| Insight | Error grouping; fleet view |
| Resources | GPU on the backends that support it; durable workflows |
| Architectures | Emulation on `c/kvm`; riscv64 workloads; Kild on a riscv64 host (experimental) |
| System database | CouchDB (experimental), with its published list of limits |
| IaC | Terraform provider; Pulumi through the bridge |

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
