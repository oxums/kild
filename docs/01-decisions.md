# Decisions

## Decision log

| # | Decision | Status |
|---|---|---|
| D1 | The core is written in Go: one static binary with three roles, `server`, `agent` and `cli`. Other languages are used per module where they fit better (see [02-tech-stack.md](02-tech-stack.md)). | Approved 2026-12-09 |
| D2 | "dynlib" does not mean native code loaded into the core process. Drop-in loading is delivered as packaged components the host spawns, plus native libraries loaded inside a separate shim process. | Approved 2026-12-09 |
| D3 | Kild's own database supports four engines, compiled into the binary: SQLite (default), Postgres and MariaDB with the full schema, and CouchDB later as an experimental engine with a published list of limits. libSQL is not provided. | Owner's instruction 2026-12-09 (explained below) |
| D4 | Trust model: friends and a small team. Hardened containers by default, stronger isolation optional. | Approved 2026-12-09 |
| D5 | Licence: Apache-2.0 for the core, SDKs and contracts. DCO for contributions, no CLA. | Approved 2026-12-09 |
| D6 | "Feature flags" means opt-in platform toggles first. A flag service for users' own apps ships later as a template. | Approved 2026-12-09 |
| D7 | AI surface: an MCP server and a sandbox API, plus an in-dashboard assistant and cloud coding VMs built on sandboxes. | Approved 2026-12-09 |
| D8 | In the infrastructure-as-code file, removing a resource deletes it on apply, but only when the destructive-change flag is passed. | Approved 2026-12-09 |
| D9 | `b/gh` is a builder that takes a GitHub workflow name, downloads the artifact that workflow uploaded, and runs the named executable from it. | Owner's instruction 2026-12-09 |
| D10 | Build cache is its own component kind, `bc/*`. | Owner's instruction 2026-12-09 |
| D11 | `c/gvisor` stays a separate backend even though `c/container` can run other OCI runtimes, so gVisor-specific patches and features have a home. | Owner's instruction 2026-12-09 |
| D12 | Workload architectures: amd64, arm64 and riscv64. Where an admin enables it on a backend, a project chooses its architecture. Placement prefers a node with that CPU; otherwise the workload is emulated, only on backends where the admin allowed emulation, and labelled slow. See [05-runtime-backends.md](05-runtime-backends.md). | Owner's answers 2026-12-09 |
| D13 | Both JavaScript isolate runners, `f/workerd` and `f/deno`, ship when functions ship. | Owner's answer 2026-12-09 |
| D14 | Environments are isolated from each other by default. A per-project flag, "Reachable from other environments", lets the project's environments reach each other's services by name. See [06-networking.md](06-networking.md). | Owner's answer 2026-12-09 |
| D15 | Fork pull requests wait for a maintainer's approval, then build and deploy with no secrets, no cache and no private network. | Owner's answer 2026-12-09 |
| D16 | Databases in PR environments start empty unless the owner turns on branching for that database. | Owner's answer 2026-12-09 |
| D17 | "Wait for CI" waits for every check and status by default. Each service can narrow it to GitHub Actions only or to named checks. | Owner's answer 2026-12-09 |
| D18 | Default retention: logs 7 days, metrics 30 days, traces 3 days, capped at 10% of the data disk. | Owner's answer 2026-12-09 |
| D19 | The SSH gateway port is chosen in the setup wizard: 2222, or 22 on a second IP address when the server has one. | Owner's answer 2026-12-09 |
| D20 | Importers after Compose: Railway, then Heroku and CapRover. Coolify and Dokploy importers go back to the ideas list. | Owner's answer 2026-12-09 |
| D21 | Sandboxes get Kild's own API first, shaped so an E2B-compatible endpoint can be added later without a redesign. | Owner's answer 2026-12-09 |
| D22 | The features in [17-adopted-features.md](17-adopted-features.md) are part of the plan. | Owner's answers 2026-12-09 |
| D23 | The "community hub" is a bundled JSON index plus bundled templates and a plain browser view. Databases are ordinary template resources with a quick-add entry. | Owner's instruction 2026-12-09 |
| D25 | Every workload gets a fixed set of platform-provided variables with a `KILD_` prefix, plus `RAILWAY_` aliases, listed in [11-platform-core.md](11-platform-core.md) and shown in the dashboard with a Reference button. | Owner's instruction 2026-12-09 |
| D26 | The dashboard has a file browser for a running service's filesystem and for volumes: list, upload, download, view, edit, delete. | Owner's instruction 2026-12-09 |
| D27 | Each service has ordered router rules that block, redirect, challenge, rewrite, change headers or override caching for matching requests, stored in a router-neutral format. | Owner's instruction 2026-12-09 |
| D28 | Proof-of-work and captcha challenges are provided by a Cap instance deployed from a bundled template (or an existing one), not by code in Kild. | Owner's instruction 2026-12-09 |
| D29 | The dashboard is dark only until P2b. Every colour is a token; light and high-contrast themes come in P2b. See [18-ui-design.md](18-ui-design.md). | Owner's answer 2026-12-12 |
| D30 | The dashboard is desktop only. Mobile triage views and the mobile app shell are dropped. | Owner's answer 2026-12-12 |
| D31 | Navigation for features not shipped yet (Sandboxes until P3, the Shell tab until P2) is shown disabled, with the phase in a tooltip. | Owner's answer 2026-12-12 |
| D32 | Every surface has a custom compact context menu with as many actions as fit; the browser's menu is never shown. | Owner's instruction 2026-12-12 |
| D33 | Resource icons come from a Notion-style picker: Twemoji, Lucide, SVGL logos and uploads, packed as gzipped binary packs embedded in the binary. | Owner's instruction 2026-12-12 |
| D34 | A service's runtime logs live on the deployment page; the panel's terminal tab is a shell only. | Owner's answer 2026-12-12 |
| D35 | All live data goes over one WebSocket (`/v1/live`) as binary protobuf frames with topic publish/subscribe; the same events are also served as HTTP streams. Replaces the SSE-first design. See `proto/kild/live/v1/live.proto`. | Owner's instruction 2026-12-12 |
| D36 | Every tunable value is a registered setting in `core/config`, resolved default → file → env → overrides per instance, workspace, project, environment and user. | Owner's instruction 2026-12-12 |
| D37 | UI animation uses Motion (springs, layout) plus CSS for simple transitions. | Owner's answer 2026-12-12 |
| D38 | Router analytics has per-service counting filters: an exclude list and an always-count list of user-agent, IP, CIDR and ASN rules, with one-click presets (search engines, AI crawlers, social media embeds, SEO tools, uptime monitors, non-browser user agents and more). See [17-adopted-features.md](17-adopted-features.md). | Owner's instruction 2026-12-12 |
| D39 | The canvas is Kild's own engine (viewport, nodes, wires, selection), not React Flow. | Owner's instruction 2026-12-12 |
| D40 | Canvas input is Figma-style: scrolling pans, Ctrl/⌘+wheel and pinch zoom. Wires fade between the two endpoints' brand colours, taken from their icons. | Owner's answers 2026-12-12 |
| D41 | Plain right-click always opens Kild's menu; Shift+right-click opens the browser's menu (can be turned off). | Owner's answer 2026-12-12 |
| D42 | Wires are never drawn by hand. They appear automatically from variable references, and from observed network traffic between two services; a traffic-only wire disappears after 4 hours without exchange (a setting). No connect handles, no drag-to-connect. | Owner's answer 2026-12-13 |
| D43 | Dragging empty canvas pans; Shift+drag draws a selection box. Cards move only while the button is held. Cards do not lift on hover. | Owner's instructions 2026-12-13 |
| D44 | Adding a service starts with a Railway-style type picker (GitHub, any Git, image/registry, database, Compose, template, function, empty, volume) that also recognises pasted input. | Owner's instruction 2026-12-13 |
| D45 | The Shell tab's terminal is wterm (vercel-labs/wterm, Apache-2.0: `@wterm/react` + `@wterm/core` WebSocketTransport), not xterm.js. It renders to the DOM, so native selection, find and screen readers work, and it can switch to WebGL for heavy output. Its 49 KB WASM core is the default; the Ghostty core (Kitty images, OSC 133 shell integration) is optional. It is a Vercel Labs experiment, so it stays behind our own small terminal wrapper so it can be swapped out. | Owner's instruction 2026-12-13 |
| D46 | A service can have several volumes attached, up to `limits.service.volumes` (default 3), and single files mounted (file mounts). On the canvas each one is its own footer tab under the node, stacked one row each, volumes first. | Owner's instruction 2026-12-13 |
| D47 | A service's Settings tab follows Railway's service settings: sections (Source, Build, Deploy, Schedule, Resources, Bandwidth, Networking, Teardown) with builder, watch paths, skipped builds, health-check timeout, liveness checks, restart policy, a cron schedule, CPU and memory limits, ingress/egress speed limits and a traffic quota, public domains and TCP proxies, and teardown draining. In P0 these are config values that the fake pipeline reads where it is cheap (CPU and speed caps in fake metrics, health-check timeout, draining delay); real enforcement comes with the P1 components: container runtime limits (`c/*`), shaping and traffic accounting (`net/bridge`), domains, certificates and TCP proxies (`ingress/*` router), schedules and restarts (runtime). See [20-service-settings.md](20-service-settings.md). | Owner's instruction 2026-12-13 |
| D48 | Volumes can share a **size group**: a named quota (max size) in the environment. Every volume that joins the group has no size of its own; together they may use up to the group's max. Groups are created from the volume form or the volume panel and joined by name from any other service's volume. Drivers declare a `sharedQuota` capability: `v/dir` enforces it with filesystem project quotas (XFS or ext4 `prjquota`) when the host has them, otherwise it reports usage and warns at the limit without blocking writes, and the UI says so. | Owner's instruction 2026-12-13 |
| D49 | `c/docker` is planned for P2 as an optional container backend that talks to an existing Docker or Podman daemon over its API socket (Podman through its Docker-compatible API) instead of Kild running crun/runc itself. Same spec allowlist, label-based adoption, differences reported as capabilities. `c/container` stays the default. Plan in 05-runtime-backends.md. | Owner's instruction 2026-12-13 |
| D24 | Single files can be mounted into a service at any path, for config files. Content comes from Kild (typed, uploaded, a variable, or a shared file), never from a host path. | Owner's instruction 2026-12-09 |
| D50 | P1 builds: `b/dockerfile` and `b/railpack` drive one shared BuildKit daemon (rootful by default, rootless when the host allows it) through the pinned `buildctl` binary with `--progress rawjson`, not the BuildKit Go client, so the BuildKit version is a download pin and not a module upgrade, and the binary stays small. Helpers (BuildKit, Railpack, RootlessKit) are downloaded on first use and checked against sha256 sums compiled in. Images go to Kild's own embedded OCI registry (`core/registry`, distribution-spec push/pull, GC and per-repository retention) instead of a bundled Zot. Contract additions (backwards compatible): build ids are idempotent (a second Build with the same id attaches; a finished one replays its result), `Source.Poll` and an upload endpoint, `REF_DELETED` events, cache `fallback_branches` and `none`. See [21-p1-build.md](21-p1-build.md). | Proposed by the build agent 2026-12-13 |
| D51 | The root agent's state lives outside the unprivileged kild user's tree: `agent.state.dir` defaults to `/var/lib/kild-agent`, root-owned mode 0700, and the agent refuses a symlink there, so root never writes through a link the kild user could plant in its own data directory. v/dir volumes default to `<agent state>/volumes`. The agent token moves out with it to `agent.token.file` = `/etc/kild/agent.token` (root:kild 0640, directory root 0755), because the server must read it and cannot enter the 0700 state directory. A second install on one host (`install.sh --name`) gets its own socket, token, state directory, workload cgroup (`/<name>`) and containerd namespace (`<name>`); its bridge prefix is `agent.network.prefix` in its `agent.yaml`. The doctor checks the directory (`host.agent_state`). | Owner's decision 2026-12-13 (state dir); token placement by the lead |

### D3 explained

Kild needs a database for its own records: users, projects, environments, deployments, component configuration. This is separate from the databases users deploy for their apps, which stay as templates.

- **Why built in:** the list of installed components is itself stored in this database, so the database cannot be loaded as a component. The engine is picked in `config.toml`.
- **Three SQL engines share one schema.** SQLite, Postgres and MariaDB each get their own query and migration files, and all three must pass the same store test suite.
- **CouchDB is different in kind.** It has no multi-document transactions and no unique constraints. It is implemented separately, later (P4b), marked experimental, with the features it cannot support listed in the docs. See [08-data-and-storage.md](08-data-and-storage.md).
- **Moving between engines:** a neutral export and import format (one NDJSON file per table plus a manifest), which is also the backup format.
- **Cost accepted:** three SQL dialects triple the migration and query review work, and the job runner has to be Kild's own because the library first chosen supports only two of the engines.

## Where the plan departs from the brief

| Brief | Plan | Reason |
|---|---|---|
| Components can run as a dynamic library | Packaged process components and a shim process for native libraries (D2) | A crash in a native library would take down every project, and Go cannot unload one |
| Each backend provides its own network system | A platform-owned network kind `net/*`; backends attach workloads to a prepared namespace or tap device | Otherwise a container cannot find a microVM by name, and isolation is implemented differently in each backend |
| Six ingress components as peers | `n/*` components have a role: router (nginx, Traefik, Envoy, built-in Caddy) or exposure (public IP, Cloudflare Tunnel, Tailscale) | They are two different things; splitting them keeps auth, logs and wake-on-request identical however traffic arrives |
| `c/container` wraps crun | `c/container` drives containerd, with crun as the runtime binary | Driving crun directly means rebuilding image pulls, layer storage, log capture and supervision |
| `c/pvm` is Firecracker without KVM | An experimental option of `c/microvm` | PVM still needs KVM plus a patched host and guest kernel, and upstream Firecracker does not support it |
| `c/kvm` for regular VMs | Implemented by wrapping Incus | Incus already provides VMs, disks, cloud-init and a console over an API |
| Attached containers must run on Docker | They run on the instance's default container backend; `c/docker` is optional | Docker adds a second image store and rewrites firewall rules |
| Thirteen function runners | Two tiers: isolate runners and one "source function" runner with a shim per language, plus `f/oci`. The brief's names remain as presets | Same user-visible result with far less code |
| Buckets can be used for volumes | Volumes are their own kind `v/*`; a bucket-backed volume is one experimental driver | Object storage is not a safe base for database files |
| Five system database engines as components | Four, built in; libSQL dropped (D3) | See above |
| Environments reach each other by `[env].[name].local` | The same names under `.internal` | `.local` is reserved for multicast DNS, and many systems never send it to a DNS server. Open question 1 |
| Builder attaches to a container backend | Builders output an OCI image to a registry; any backend pulls it | microVM, gVisor and Kubernetes backends cannot share one image store |
| Railway's `railway.toml` style config | A YAML project file with plan and apply | Railway itself has deprecated that format |

New component kinds that were not in the brief: `net` (network), `v` (volumes), `bc` (build cache), `g` (source provider), `o` (telemetry store), `ai` (model provider), and with the adopted features `dns` (DNS provider), `chat` (chat platform), `q` (queue store) and `kv` (key-value store).

Built into the core first, with an internal interface so they can become component kinds later: registry, backups, the internal job runner, email and webhook notifications, secret store, vulnerability scanner.

## Open questions

1. Cross-environment names: the owner wrote `[env].[name].local`. The plan uses `<environment>.<service>.internal` because `.local` is reserved for multicast DNS. Confirm or override.
2. With "Reachable from other environments" on, should a protected environment (production) be reachable too, or need its own opt-in? Default in this plan: reachable; fork PR environments are always excluded.
3. Is riscv64 only a workload architecture, or also a platform Kild itself runs on? Default: workloads first; Kild on a riscv64 host is experimental in P4b.
4. The plan now carries about forty adopted features. The second-wave rule in [15-roadmap.md](15-roadmap.md) keeps them out of the critical path, but the order inside each wave is not set yet.

## Facts to verify before relying on them

The research ran out of web-search budget partway through, so these were not confirmed against a primary source.

| Claim | Affects |
|---|---|
| Whether cheap VPS providers (Hetzner Cloud, DigitalOcean and others) expose `/dev/kvm` | How prominent microVMs can be |
| Memory footprint of the VictoriaMetrics, VictoriaLogs and VictoriaTraces trio on a 1 to 2 GB VPS | The default telemetry store |
| Whether containerd can unpack one image to several snapshotters in one call | Sharing images between containers and microVMs |
| Whether the Cloudflare remote tunnel API accepts wildcard hostnames | `n/cf` wildcard design |
| Whether nftables concatenated interval sets support the cross-node isolation rule as designed | Multi-node network isolation |
| Whether Firecracker and nested virtualisation work in WSL2 on the developer's machine | Dev workflow for `c/microvm` |
| What Railway's "feature flags" currently is: research produced two different answers | Wording of the parity table only; D6 stands |
| Licences of PgBouncer, WAL-G, pgBackRest, SeaweedFS, Huma and several others quoted from memory | Bundling decisions |
| Several CVE ids quoted for Coolify, crun and Firecracker looked malformed | Citations only; the lessons drawn from them do not depend on the ids |
| Current versions of every library named in [02-tech-stack.md](02-tech-stack.md) | Pinning |

Added with the later decisions, from memory and not checked:

| Claim | Affects |
|---|---|
| `sqlc`'s MySQL engine accepts the MariaDB syntax the schema needs, and MariaDB's `SKIP LOCKED` behaves like Postgres's for job leasing | D3, the job runner |
| Firecracker and gVisor have no riscv64 support; gVisor does not run under user-mode emulation | D12 capability table |
| User-mode emulation is reliable enough for Go, JVM and Node workloads | D12; emulated workloads may need a "best effort" label, not only "slow" |
| containerd, crun, BuildKit, Zot and the Victoria trio publish riscv64 builds | Whether Kild can run on a riscv64 host at all |
| Nx's self-hosted remote cache API and Go's `GOCACHEPROG` are stable interfaces | Tool caches |
| GitHub check runs allow action buttons (three at most) and report who clicked | Approve from GitHub |
| The Coraza module for Caddy and the `libdns` provider packages are maintained | Firewall, `dns/*` |
| Cap's standalone server has an API to create site keys and a server-side token verification endpoint, and its licence allows bundling a template | D28 |
