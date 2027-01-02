# Service settings

A service's **Settings** tab is its config, rendered from the resource kind's JSON Schema (`core/api/schemas.go`, mirrored for the mock backend in `web/src/mock/schemas.gen.json` and checked by `TestMockSchemaMirror`). Every field is part of the resource's `config`, so it is staged and deployed like any other change and is reachable through the API (`POST /v1/environments/{id}/changes`, path `config.<field>`). The layout follows Railway's service settings; what enforces each value is in [D47](01-decisions.md). In P0 the fake pipeline reads some of them; the rest are stored until their P1 component lands.

Sections fold. A folded section shows one row (icon, title, a summary of its values); the open/folded state is remembered per browser (`ui.forms.sections.remember`), and `ui.forms.sections.collapsed` lists the sections that start folded.

## Source

| Field | Meaning |
|---|---|
| `repo` | The connected repository, `github.com/owner/name`. Disconnect asks first. |
| `rootDirectory` | Folder the build and start run in, for monorepos. Hidden behind "Add root directory" while empty. |
| `branch` | Pushes to this branch deploy to this environment. |
| `autoDeploy` | Deploy on every push to the branch (default on). |
| `waitForCi` | Deploy a push only after its checks pass. |

## Build

| Field | Meaning |
|---|---|
| `builder` | `auto` (default), `dockerfile`, `buildpacks` or `static`. |
| `dockerfilePath` | Only with the Dockerfile builder; relative to the root directory. Hidden while `dockerfileInline` is set. |
| `dockerfileInline` | Only with the Dockerfile builder: the Dockerfile's text, built instead of the repository's (D72). At most `deploy.build.dockerfile_inline_max_bytes` (64 KiB), checked when staged and when built. |
| `staticDir` | Only with the static builder: the folder served after the build. |
| `watchPaths` | Gitignore-style patterns. A push deploys only if it changes a matching file; empty deploys every push. |
| `skipBuilds` | Reuse the image when the same source was already built. |
| `buildCache` | `default` (as `deploy.build.cache` says for its environment), `on` or `off`. |

### Builders

- **Auto-detect**: the Dockerfile if the repository has one, else buildpacks.
- **Dockerfile**: BuildKit builds `dockerfilePath`.
- **Buildpacks**: Cloud Native Buildpacks detect the language.
- **Static site**: serves `staticDir` with a small web server.
- **GitHub Actions artifact** (`actions`, D9): a workflow builds; Kild waits for its run on the pushed commit, downloads the artifact it uploaded (`ghArtifact`), and runs `ghExecutable` with `ghArgs` on `ghBaseImage`. `ghWorkflow` names the workflow file or name. Needs `b/gh` and the GitHub App.

### Inline Dockerfile

`dockerfileInline` is Compose's `build.dockerfile_inline` (D72). With a repository it replaces the repository's Dockerfile and the repository is the build context; without one the service still builds, with an empty context, for a Dockerfile that downloads what it needs (`templates/pocketbase.yaml`). The build goes to a `b/dockerfile` instance even when another builder is the default (unless the service binds a builder itself); without one, `b/railpack` builds it with the same BuildKit Dockerfile frontend. Changing it counts as a new source for skipped builds.

### Watch paths

Same syntax as `.gitignore` (`/src/**`, `!docs/**`). Several lines can be pasted at once.

### Skipped builds

When a deployment's source (commit and root directory) matches an image already built, that image is reused.

### Build cache

Builds take over what earlier builds made: layers, package caches, and the caches of tools such as Turborepo. Off, every build starts from nothing and leaves nothing. **Clear** deletes what only this service uses and has it ignore what others use too. See the [build cache guide](../site/src/content/docs/guides/build-cache.mdx#build-without-the-cache).

## Deploy

| Field | Meaning |
|---|---|
| `startCommand` | Overrides the image's command. |
| `healthcheckPath` | A new deployment takes traffic once this answers 200. |
| `healthcheckTimeout` | Seconds to wait for that before the deployment fails (default 300). The fake pipeline fails a deployment whose simulated start takes longer. |
| `livenessChecks` | Keep calling the health check while running. |
| `livenessInterval`, `livenessThreshold` | How often, and after how many failures in a row it is restarted. |
| `restartPolicy` | `never`, `on-failure` (default) or `always`. A start that fails (no space left, a device that is gone) is a failure, not a clean exit. |
| `restartMaxRetries` | With `on-failure`: give up after this many restarts. |
| `runAsUser` | The user the process runs as instead of the image's `USER`: a name or uid, optionally `:group` (Compose's `user:`, Railway's `RAILWAY_RUN_UID`). See [Volume permissions](#volume-permissions). |
| `volumeOwner` | `uid` or `uid:gid` that owns a new volume's files. See [Volume permissions](#volume-permissions). |

### Releases

`release` sets how a new version takes traffic (D196). `rolling` (default): all at once, once healthy. `blue-green`: the new version starts at full size next to the old one with no traffic; a private tester header reaches it; Switch traffic moves everything at once, and the old version is kept `blueGreen.keep` seconds (`release.bluegreen.keep`) so Switch back is instant. `canary`: a share of requests in steps, each held for a time or until promoted, while analysis compares the new version with the old one.

| Field | Meaning |
|---|---|
| `strategy` | `rolling`, `blue-green` or `canary`. TCP and UDP ports allow blue-green only; services that sleep when idle and crons stay rolling. |
| `steps` | Canary: `[{weight, duration}]` or `[{weight, approval: true}]`. Weight is 0.1 to 100 percent and never goes down; a timed step lasts at least `release.step.min_duration`; at most `release.steps.max` steps. |
| `analysis` | `[{metric, percentile, query, threshold, max, fromStep}]`. Metrics: `error_rate` (5xx percent; threshold in points, default 1), `latency` (a percentile, default p95; threshold in percent, default 20), `restarts` (default 0 more than the old version), `query` (a query grouped by `deployment`). Too little traffic (`release.analysis.min_requests`) is inconclusive, never a pass. |
| `onFailure` | `abort` (default) or `pause`, when analysis fails or an approval step times out (`release.gate.timeout`). |
| `sticky` | Keep each visitor on the version they first got (cookie `release.sticky.cookie`). Default on. |
| `header` | `{name, value}`: a tester header that reaches the new version at any share. The value is 8 to 256 visible characters. |
| `blueGreen` | `{keep, autoSwitch, preview}`. |

Both versions share the service's databases while a release runs: keep schema changes backwards compatible. Act on a running release from the deployment's rollout bar, the service's context menu, `kild release status|promote|promote-full|pause|resume|abort|switch|switch-back`, the API (`GET /v1/deployments/{id}/rollout`, `POST /v1/deployments/{id}/rollout/{action}`), MCP or the assistant.

### Container backend

The picker at the top of Deploy chooses the container backend instance the service runs on (services, databases and cron jobs; functions choose a runner instead). **Default** names the instance it resolves to now and where that comes from: the environment's `backend` binding, `deploy.instance.c`, the instance marked default, or the only enabled one. Each other row is an instance with its component's icon and what it trades: `c/container` is fastest and shares the host's kernel; `c/gvisor` puts a user-space kernel in between (strongest isolation, slower system calls and disk I/O); `c/docker` runs on an existing Docker or Podman daemon with its own networks and named volumes. The card's context menu has the same choices under **Container backend ›**.

A deployment is refused when a volume of the service would start empty because a setting, the environment's binding or the default gives it another backend or volume driver (`emptyVolumes` in `core/deploy/volume_place.go`). It is checked before anything is stopped, against the last deployment that went live. A choice on the service itself is let through, because the picker says it first. Naming the backend a service runs on also keeps the volume driver its data is with.

**Volume driver** shows below it for a service with volumes: where they are kept. **Default** is the driver Kild picks because it fits the backend; the others are every driver that backend can mount from (directories for containers, disk images for microVMs, claims for a cluster). A backend with volumes of its own (`c/docker`) has none to pick. Another driver than the one the data is with starts on empty volumes, so the picker asks first. API: `patch.bindings.volumeDriver`, checked like the backend (422 `driver_unusable`); the choices are `drivers` on each backend of `GET /v1/resources/{id}/backends`.

A backend that can't run the service is listed but disabled, with why and how to fix it:

| Reason | Fix |
|---|---|
| The instance is turned off | Turn it on in Settings → Components, or pick another |
| An admin restricted it to other projects | Ask for access in Settings → Components → the instance → Access |
| It can't join the environment's private network (it lacks `netns`: `c/docker` next to `net/bridge`) | Pick `c/container` or `c/gvisor` |
| It can't mount volumes and the service has some | Detach them, or pick a backend with volume support |

The API refuses the same choices (422 `backend_unusable`, `backend_unknown`). A choice that works but has consequences asks first: moving a service with volumes between backends that keep volume data differently (`c/container` and `c/gvisor` share the volume driver's directories; `c/docker` keeps Docker named volumes) starts it on empty volumes there, so back them up and restore them after the switch.

The change is staged with the other settings (the line under the picker says what moves and when) and needs a deploy. That deploy starts the new replicas on the new backend; the old deployment is stopped on the backend it ran on (its snapshot records it), after the overlap, or first when the service has a volume. Logs, metrics, the shell and the file browser follow the deployment that serves, so they move with it. `GET /v1/resources/{id}/backends` lists the choices with `usable`, `reason` and `warnings`; stage `{"op": "update", "resourceId": "…", "patch": {"bindings": {"backend": "agent:gvisor"}}}` to bind one, `null` to return to Default.

### Liveness checks

Without them the health check only gates a new deployment. With them it keeps running, and a service that stops answering `livenessThreshold` times in a row is restarted.

### Restarts

Whatever ends a replica that runs (a deployment that replaces it, **Restart**, a failed liveness check, a workload nothing owns any more) ends it the same way: the image's stop signal, up to `deploy.stop.grace`, and only then SIGKILL. **Restart** takes the replicas that are not ready first, and then `deploy.restart.at_once` (1) of the others at a time: out of the routes and the service's name, `deploy.cutover.settle`, the signal, a new process, and the next one only once it is ready. So a service with several replicas answers all the time, and one that does not come back leaves the others as they were. A deployment that starts while a replica ends for a restart goes first: the old version does not start again. With one replica there is a gap from the signal until it is ready again. A restart that Kild itself was stopped in goes on when it is back, and until then no replica counts as crashed.

Replicas have the names people count by, from `Replica 1`, in every message and log line. Labels (`kild.replica`) and `GET` answers keep the index, from 0.

### Volume permissions

Images that run as a non-root user (n8n as `node`, Odoo, LibreChat, RustFS…) must be able to write their volume (D71). So a new, empty volume is prepared once, before the first start that mounts it: where the image has files at the mount path they are copied in with their owners and modes, as Docker does for a new named volume; where it has none, the volume's root is given to the user the service runs as. A volume that already holds data is never touched, and nothing is walked again on later starts. With user namespaces the owners are mapped into the service's ID range.

| Setting | Meaning |
|---|---|
| `runAsUser` (service) | Run as this user instead of the image's. |
| `volumeOwner` (service) | Give a new volume's files to this `uid[:gid]` instead of the image's owner or the user. |
| `volumes.copy_up` (config, per project or environment) | Off: don't copy the image's files (Docker's `volume-nocopy`); the root still goes to the user. |
| `copyUpMaxMiB` (c/container) | Largest copy; above it the start fails with what to do instead of filling the disk. |
| `volumes.fix_permissions.timeout` (config) | Longest a permission fix may run. |

Volumes made before this (owned by root) are fixed with **Fix volume permissions…** in the volume's menu or panel, `kild volumes fix-permissions <volume>`, or `POST /v1/environments/{env}/volumes/{id}/fix-permissions` with `{"confirm": true}` (optionally `"owner": "1000:1000"`; `GET …/permissions` says what it would use). It gives every file to the service's `volumeOwner`, a numeric `runAsUser`, or the user its workload runs as, recursively and without following symbolic links, writes progress to the service's logs and is audited. Restart the service afterwards. When a service crashes with "permission denied" on a path in one of its volumes, the deployment's message says so and points here. c/docker relies on Docker's own copy-up: `volumeOwner` is not applied there, and a path the image lacks stays root's.

### Workflows

`workflows` lets Kild run the workflows of this service or function (D380): code that goes on after a crash, a deployment or a week of waiting. The app serves the handler of `@kild/workflows` at `/.kild/workflows`, and Kild asks it there. With the setting on it gets three variables: `KILD_WORKFLOW_KEY` proves that a request comes from Kild, and `KILD_WORKFLOW_URL` and `KILD_WORKFLOW_TOKEN` start workflows and send events. The path is closed to everybody else. Turned off, no run starts, and the ones in progress wait until it is on again or somebody cancels them. How much runs at once, how often a step is tried and how long runs are kept are the `workflows.*` settings, for the instance, a project or an environment.

A run stays in the version it began in (D434). When a new one is deployed, the old one stops and is kept asleep, and starts for the time a run of it goes on, with one replica that nobody else reaches. Then it has `KILD_WORKFLOWS_ONLY=true`, so that it can leave out what only the version that serves should do: migrations at its start, schedules in the process, reading a queue. It keeps the variables it was deployed with. While the service is paused or stopped its old versions rest too, and their runs go on when it runs again. The image is deployed by the digest its tag names at that moment. A service with a volume keeps no old version, and its runs go on in the new one. `deploy.hold.*` says how long steps may end and how many old versions are awake at once, `workflows.versions.*` how long one stays whose runs wait for a person.

## Schedule

`cronSchedule` runs the service on a schedule instead of always on: five fields (minute, hour, day of month, month, weekday), in UTC, with lists, ranges, steps, names and `@hourly`/`@daily`/`@weekly`/`@monthly`/`@yearly`, as in crontab(5). When both day fields are set, a day matching either runs. The form shows the schedule in words and the next runs; the presets are `ui.forms.cron.presets`.

## Resources

`replicas`, `cpuLimit` (vCPU, in steps of 0.25), `memoryLimit` and `sleepWhenIdle`. The fake metrics never exceed the CPU and memory limits.

### GPU

`gpu` `{count, vendor, model}` (D381, `core/deploy/gpu.go`): how many GPUs each replica gets for itself alone, and if it matters whose and which. `{"count": 1}` is any, `{"count": 1, "model": "RTX 4090"}` one of that model. A part of a card (MIG) and graphics that are built into a processor are only given to a service that names them. An admin has to allow the project to use GPUs (`gpu.allowed`), and to turn them on in the container backend. Without that the change is refused, in a project file and in Terraform too. A service that names neither a maker nor a model gets one of `gpu.vendor.default`, which a project can set for itself.

The service runs on a machine that has them free. When none has, it waits with the reason, and starts by itself once one is free. Without a spare GPU each deployment stops the old version before the new one starts. A service that sleeps gives its GPU back, unless `gpu.sleep.keep` is on, and is stopped even with `pauseWhenSleeping`. Setting it is not on the service's page yet: `kild service set web --gpu 1`.

### Pause when sleeping

`pauseWhenSleeping` (D466, off): when the service sleeps, for whatever reason, its containers are paused instead of stopped. It wakes in milliseconds and keeps what it has in memory, which stays in use. It does not need `sleepWhenIdle`. A change of it restarts nothing: switched on it counts the next time the service falls asleep, switched off it stops the one that is paused. It works with c/container; elsewhere the service is stopped as without it, and the deploy logs say why. What it gives, what it costs and what ends a pause: [Sleeping services](../site/src/content/docs/guides/sleeping-services.mdx).

### Architecture

`architecture` (P3, D91): `default` (the project's `runtime.architecture`, which is the server's own unless changed), `amd64`, `arm64` or `riscv64`. A service on another architecture than the server's is built for `linux/<arch>` (BuildKit gets the platform) and runs on a node of that architecture. Without one it runs under QEMU user-mode emulation on the server or a node where that is turned on: one click on the machine's page (Settings, Nodes; D410). Where no machine can run it, the deploy fails before it starts and says what is missing. Emulated deployments carry an "emulated" label in the deployment list and sheet, and their health-check timeouts are multiplied by `deploy.emulation.health_factor`.

### Memory priority

`memoryPriority` (P2b): `auto` (the environment's `memory.priority.default`; previews take `memory.priority.preview`), `critical`, `normal` or `low`. It sets the workload's `oom_score_adj` (`memory.priority.<class>.oom_score_adj`, -900 / 0 / 800, as Kubernetes does for Guaranteed, Burstable and BestEffort pods) and protects part of its memory from reclaim with cgroup v2 `memory.low` (`memory.priority.<class>.protect_percent` of the limit, systemd's `MemoryLow`). When the host runs short (`/proc/meminfo` MemAvailable below `memory.pressure.available_percent`, or memory PSI "full" above `memory.pressure.psi_full_percent`, held for `memory.pressure.sustain`), Kild puts services to sleep in `memory.pressure.order` (over their limit first, then low, then normal; previews and the largest first inside a class; never critical services or cron jobs), one per `memory.pressure.cooldown`, and says why in the activity feed and a `memory.pressure` notification, like systemd-oomd. Kild itself keeps `memory.reserve.kild_oom_score_adj`.

### OOM kill threshold

Sizes count in steps of 1024 wherever somebody writes one, so `1.5gb`, `1.5g` and `1.5GiB` are the same (`hostmem.ParseSize`; the dashboard and Docker do so too). Until version 0.1.5, `memoryKillAt`, templates and the command line read `gb` as 10^9. A deployment from before keeps its kill line (`Snapshot.units1024`), and the next one says what changes.

`memoryKillThreshold` turns `memoryLimit` into a soft limit (cgroup v2 `memory.high`: over it the service is throttled and reclaimed, never killed) with a separate, higher kill line (`memory.max`) at `memoryKillAt`: `+25%` of the limit (default `memory.kill_at.default`) or a size like `1.5GiB`. `memory.oom.group` kills the whole workload at the kill line (`memory.oom_group`), so no half-dead process group is left. The card shows the throttled band, a `memory.over_limit` warning comes after `memory.over_limit.warn_after` above the soft limit, and a kill says "Killed: over the kill line". Runtimes are told the soft limit and not the kill line (below). The backend capability is `memorySoftLimit`: c/container supports it on cgroup v2 with the memory controller; c/docker and cgroup v1 hosts do not, and the service keeps one hard limit at `memoryLimit` (the deployment log says so).

### What programs are told

Every service with a memory limit gets `KILD_MEMORY_LIMIT` in bytes (and `KILD_MEMORY_KILL_AT` with a threshold). One without a limit gets `KILD_MEMORY_AVAILABLE`, a share of what its machine has free, by priority (`memory.priority.<class>.available_percent`: 75, 50, 25) and divided by its replicas there. It is left out below `memory.runtime.available_min` or twice what the service has used, on any machine (P4b, D419).

`memorySizeRuntimes` (on by default, advanced) also sizes runtimes to the limit: `GOMEMLIMIT` (`memory.runtime.go_percent`, 90), `NODE_OPTIONS=--max-old-space-size` (`memory.runtime.node_percent`, 75, with `memory.runtime.node_beside` of room beside it where there is no threshold), `JAVA_TOOL_OPTIONS=-XX:MaxRAMPercentage` (`memory.runtime.java_percent`, 50), and with a threshold `DOTNET_GCHeapHardLimit` (`memory.runtime.dotnet_percent`, 75). Without a limit only `GOMEMLIMIT` is set, since it is the one that is not a hard line. A variable of the service or the image wins, except that the flag is added to a `NODE_OPTIONS` or `JAVA_TOOL_OPTIONS` of the service that names no heap size. A service that ran with its memory limit and without a heap size for Node, Java or .NET is not given one, until somebody switches `memorySizeRuntimes` on (not only the default). The sizes are made once for each deployment and kept with it. They reach a workload as `WorkloadSpec.env_defaults`, which is no reason to replace a running one, and the deployment's log says what was told. In a Kubernetes cluster only `KILD_MEMORY_LIMIT` is set: nobody here knows its machines, the image's variables, or what runs there.

### Swap

`memorySwap` (P4b, D409, advanced) is how much of its memory each replica may move to the machine's swap: `auto`, `off`, or a size like `512MiB`. `auto` goes by the memory priority (`memory.priority.<class>.swap_percent` of the limit: 0, 50 and 100), and is no more than the service's part of the machine's memory is of the swap that is shared out, with `memory.swap.min_share` (64 MiB) as a floor. `memory.swap.keep_percent` (10) of the swap stays with the system, and on a slow disk everybody gets `memory.swap.slow_percent` (25) of that. Databases, key-value stores and queues get none unless their priority is low. A service without a memory limit gets a share by what it used at most.

It becomes `memory.swap.max` of the workload's cgroup. A machine's swap can be left to the system instead (`memory.swap.manage`, or **Manage swap** in Nodes for one machine, D408): then `auto` means any amount, and `off` and a size still count. While a service is asleep and only paused, `auto` means any amount too, unless its priority gives it none (D467). A change of who manages it, and swap that is added to a machine, change running workloads at once where the backend can (`Capabilities.swap_limit.live`): c/container and c/docker can, Podman gets it with the next deployment. Docker takes a swap limit only with a memory limit, and Kubernetes decides itself.

## Bandwidth

| Field | Meaning |
|---|---|
| `ingressLimit`, `egressLimit` | Bytes per second, 0 = unlimited. The slider stops are `ui.forms.rate.steps`. |
| `quotaPeriod` | `off`, `hourly`, `daily`, `weekly` or `monthly`. |
| `quotaInbound`, `quotaOutbound` | Bytes allowed per period; 0 = no limit that way. |
| `quotaAction` | When used up: `notify` (default), `throttle` or `block`. |

## Networking

The private hostname (`<hostname>.internal`) and `domains`, a list of public endpoints:

```json
[
  { "kind": "generated", "host": "web-app-x7k2.kild.localhost" },
  { "kind": "custom", "host": "console.example.com", "targetPort": 9001 },
  { "kind": "tcp", "host": "tcp.kild.localhost", "port": 5432, "publicPort": 23817 }
]
```

A web domain (`generated` or `custom`) goes to the service's `PORT` unless it sets `targetPort` (1–65535; 0 or absent = `PORT`), like Railway's per-domain target port (D73). The router keeps one HTTP route per service and port, id `<resource>:<port>`, so every per-route feature (rules, pages, maintenance, sticky sessions, certificates, access logs) applies to each. The generated domain stays on `PORT` unless given its own. The service's `PORT` is its `PORT` variable, else the first web domain's legacy `port` (entries made before D73 carry one), else `deploy.service.default_port`; the Settings row shows `PORT 8080` when a domain follows it and `Port 9001` when it has its own. A target port nothing listens on answers with the router's upstream error page, as a wrong `PORT` does. `targetPort` on a `tcp`/`udp` entry is refused: those forward to `port`.

Generated domains are `<service>-<random>.<ui.forms.domains.base>`. A service may have several (D75), each on `PORT` or its own `targetPort`, and any number of web domains may share a port; a second one gets another random suffix, or `<service>-2.<base>` when `ui.forms.domains.suffix_length` is 0, and a host may appear only once per service (the API refuses a repeat). A custom domain needs a CNAME to the service's first generated domain (ALIAS/ANAME at a root domain). Limits: `ui.forms.domains.max`, `max_generated`, `max_custom`, `max_tcp`. A template with several web domains (minio's API and console) gets a generated domain for each.

A `tcp` or `udp` entry forwards public port `publicPort` to `port`; a `tcp` entry may set `"proxyProtocol": true` so each connection starts with a PROXY protocol v2 header carrying the client's address (refused on `udp`). Its row shows the port's live state (listening, no replica, asleep, refusing, error) and a Test connection action; see [networking](06-networking.md#tcp-and-udp-ports) and D98.

### Analytics

`analytics` sets which of the router's requests count in the service's Analytics tab (D38, D241): `{count, exclude, alwaysCount, presets, off}`. `count` is `all-except-excluded` (default) or `only-allowlisted`. `exclude` and `alwaysCount` are lists of `{kind, value, note}` with kind `ua` (the user agent contains the value, any case), `ua-exact`, `ua-regex` (RE2), `ip`, `cidr` or `asn` (needs `geoip.asn.path`); Always count beats Exclude. `presets` is `[{id, version}]` from `GET /v1/analytics/presets` (search engines, AI crawlers, social embeds, SEO tools, uptime monitors, Kild's own checks, non-browser user agents, headless browsers, feed readers, scanners, private addresses); absent, the service follows `analytics.filters.default_presets`. `off: true` stops counting the service. At most `analytics.filters.max_rules` rules of `analytics.filters.max_rule_bytes` each. Changes apply to requests from then on; Recount (`kild analytics recount`) applies them to the hours the raw logs still hold. See the [analytics guide](../site/src/content/docs/guides/analytics.mdx).

### Webhook inspector

`capture` lists paths whose requests Kild records, with the service's answer, on the Webhooks tab, a section of Settings (D210, D275): `[{path, keepCount, keepAge}]`. A path is matched exactly, or as a glob when it has `*` (`/hooks/*`); at most `inspector.rules.max` per service, no query, fragment or spaces. `keepCount` (else `inspector.keep.count`) and `keepAge` in milliseconds (else `inspector.keep.age`) bound what is kept. The router sends matching requests through a listener in the core, which passes them on untouched; on n/caddy and n/nginx they go straight to the service when the core is down. Changes need no restart. Headers in `inspector.redact.headers` are masked for anyone without Edit and left out of replays unless kept on purpose (D277). See the [webhook inspector guide](../site/src/content/docs/guides/webhook-inspector.mdx).

### Web application firewall

`waf` turns on the OWASP Core Rule Set for the service's requests (D217, D295 to D298): `{enabled, mode, paranoia, threshold, exclusions}`, every field optional, unset fields following the `waf.*` settings (instance, workspace, project, environment). It runs in `n/caddy` only, as the check after the router rules and before the access policy; staging it for a service another router serves is refused with the router to use. `mode` is `detect` (default: matches are logged, nothing is blocked) or `block` (403). `paranoia` is 1 to 4 and `threshold` the inbound anomaly score that blocks (5: one critical match). `exclusions` is `[{rules, path}]`: rule ids skipped on an exact path, under `/prefix/*`, or everywhere when `path` is empty; an id the bundled rule set does not have is refused (`kild waf rules` lists them). Request bodies are inspected up to `waf.body.inspect_bytes` (128 KiB) and the rest streams through unread (`waf.body.on_oversize`: block answers 413 instead); allowed methods and body types are `waf.allowed_methods` and `waf.allowed_content_types`. A firewall error lets the request through and is logged as `waf-error` unless `waf.on_error` is block (503). Matches show in the HTTP log as `waf:<ids>` (blocked) or `waf-detect:<ids>` (would have been blocked), where the line's menu offers Add exclusion. Changes need no restart. See the [firewall guide](../site/src/content/docs/guides/rate-limits-and-challenges.mdx#web-application-firewall).

## Egress

Where the service may connect to (D89). The project sets the policy (Egress page, `egress.mode` and `egress.allow`); a service may set its own mode.

| Key | Values | Notes |
|---|---|---|
| `egressMode` | `inherit` (default), `open`, `allowlist` | `allowlist` limits this service to its own entries (plus the project's list when the project is open); under a project allow-list, only its entries inside that list. `open` applies only under an open project: a project allow-list is a hard limit no service can widen. |
| `egressAllow` | names and CIDR ranges, up to 256 | Under a project allow-list, a hard limit: with mode `allowlist` the service's entries inside it narrow it, entries outside it are ignored (the effective policy lists them as `ignored`). Under an open project, the service's own list. `*.example.com` matches any name below example.com, not example.com itself. |

Both take effect on the next restart. Bytes sent and received per service are on the project's Egress page.

Tunnel domains (D88) add one more `domains` kind: `{ "kind": "tunnel", "host": "app.example.com", "exposure": "<n/cf or n/ts instance id>" }`, published through Cloudflare Tunnel or Tailscale with no public port.

## Teardown

With `teardownEnabled`, the old deployment keeps serving for `drainingSeconds` after the new one is healthy, then stops. The fake pipeline holds old deployments in Draining for that long.

## Image updates

Services and databases deployed from an image (not built from a repository) can pick up new versions (core/autoupdate, D60). Each check reads the image's registry every `autoupdate.interval` (6h) or on `imageUpdateSchedule` (cron, UTC): one HEAD request for the digest track, the tag list otherwise. Every field left on "Project default" takes the project's `autoupdate.default.*` setting.

| Field | Meaning |
|---|---|
| `imageUpdates` | `default` (the project's `autoupdate.default.mode`, off unless changed), `off`, `notify` (say when a version is out), `stage` (stage it for review: a changeset with the new tag, or the new digest pulled ahead), `auto` (apply it). |
| `imageUpdateSource` | `image`: the registry. `template`: the version Kild's template recommends now (services added from a template; a newer `ui.add.versions.*` default is an update). |
| `imageUpdateTrack` | `digest` (same tag, rebuilt image), `patch` (1.2.3 → 1.2.9), `minor` (→ 1.9.0), `major`, or `pattern`. Tags keep their precision (17.2 moves to 17.3, not 17.3.1) and variant suffix (`-alpine`), as Renovate does. |
| `imageUpdatePattern` | Pattern track: a regular expression; a `(?P<version>…)` group picks what is compared (numbers numerically). |
| `imageUpdateWindow`, `imageUpdateWindowLength` | Maintenance window: cron for when it opens (UTC) and minutes it stays open. Automatic updates wait for it; by-hand updates don't. |
| `imageUpdateBefore` | Save first: `none`, `snapshot` (every attached volume, needs v/btrfs or v/zfs), `backup` (the update waits for it), `both`. If saving fails the update does not deploy. |
| `imageUpdateSoak` | Seconds the new deployment is watched (default 300). |
| `imageUpdateRollback` | If it crashes while watched, roll back, set the image back (tag updates) and skip that version (default on). |
| `imageUpdateRestore` | On failure also restore what was saved: a backup restore starts (swap it in when ready); snapshots wait on the Updates screen. |
| `imageUpdateSkip` | Versions never applied automatically; globs work (`2.*, *-rc*`). `autoupdate.default.skip` adds to it. |

Digest updates deploy `image:tag@sha256:…`; tag updates change the service's image through a changeset (the environment's history shows it). A database's new major version is staged for review instead of applied unless `autoupdate.database_major_auto` is on. Settings › App updates and `kild updates` show each service's versions, the changelog link (from the image's `org.opencontainers.image.source` label), what was saved and the history, and check, update, skip, unskip or restore by hand.

## Backups

Databases: `off`, `daily` or `hourly` snapshots.

## Storage

Volumes: the size.

## File live reload

A file mount's `onChange` (P2b) says what a content change does: `redeploy` (default), `signal` or `command`. With `signal` or `command`, and `deploy.files.live_reload` on, applying a change that only touches such files rewrites them in place in the running replicas (same inode, so single-file bind mounts see it; Kubernetes ConfigMap volumes have the same limit, kubernetes#50345), then sends `reloadSignal` (default `deploy.files.reload_signal`, SIGHUP) to the main process or runs `reloadCommand` with `sh -c` (timeout `deploy.files.reload_timeout`), like configmap-reload and Reloader. No new deployment is made; the serving one shows "Reloaded … live". Anything else in the change, a variable or secret change, a backend without `liveFileReload`, or a replica that is not running falls back to a normal redeploy. A shared file mounted by several services redeploys (or live-reloads) every service that mounts it.

## What a change needs

Every setting declares what a change of it needs before it takes effect (D74): the schema annotation `x-kild-impact` on each property (absent: `deploy`), and the same rule for resource fields in `core/api/impact.go`. A staged set needs the most any of its changes needs; Review shows a badge per change, and the canvas action reads **Deploy**, **Restart** or **Apply**.

| Impact | What applying does | Settings |
|---|---|---|
| `none` (Instant) | Nothing restarts. Staged, it applies at once as its own revision (`envs.changes.instant_apply`; on environments that require approval only for members who manage them, unless `envs.changes.instant_skips_approval`). | `autoDeploy`, `waitForCi`, `ciChecks`, `ciCheckNames`, `watchPaths`, `skipBuilds`, every `imageUpdate*` setting, database `backups`, bucket `maxBytes` and `cors`, `routerRules`, `errorPages`, `buildingPage`, `tracing`, `pauseWhenSleeping`; icon, canvas group, `dependsOn` (read when a deployment starts); the name, while the private hostname stays the same. |
| `restart` | A new deployment that runs the serving image and commit again: no build, no pull, the usual rollout (health check, pre-deploy command, drain). | `startCommand`, `healthcheckPath`, `healthcheckCommand`, `healthcheckTimeout`, `livenessChecks`, `livenessInterval`, `livenessThreshold`, `restartPolicy`, `restartMaxRetries`, `preDeployCommand`, `preDeployTimeout`, `runAsUser`, `volumeOwner`, `workflows`, `cronSchedule`, `cronOverlap`, `cronTimeout`, `replicas`, `cpuLimit`, `memoryLimit`, `gpu`, `memoryPriority`, `memoryKillThreshold`, `memoryKillAt`, `memorySizeRuntimes`, `memorySwap`, `maxConnections`, `sleepWhenIdle`, `sleepAfter`, `stickySessions`, `ingressLimit`, `egressLimit`, `quota*`, `domains`, `teardownEnabled`, `drainingSeconds`, `simulateCrash`; hostname, a rename that moves an automatic hostname, attached volumes, file mounts (reloadable ones still reload live), run-time variables, and any variable of a service not built here. |
| `deploy` | Builds (or pulls) anew, as before. | `repo`, `branch`, `image`, `rootDirectory`, `builder`, `gh*`, `dockerfilePath`, `dockerfileInline`, `staticDir`, `simulateBuildFailure`, volume `sizeBytes` and size groups (sizes reach the driver when a mounting service deploys), bucket `publicRead`, `publicList` and `publicPrefixes` (kept for review: they expose data); build-time variables (scope build or both) of a service built from a repository or an inline Dockerfile; bindings; adding and deleting resources. |

With nothing serving, a restart-level change deploys. A new setting without an annotation counts as `deploy`; `TestEveryConfigSettingHasAnImpact` asks every schema property to declare one.

## Schema hints for plugin authors

Any component's config schema can use the same widgets through `x-ui`:

| Hint | Effect |
|---|---|
| `widget` | `richselect` (with `options: [{value, label, description, badge, badgeTone, docs}]`), `stringlist`, `cron`, `rate`, `connection` (with `icon`), `domains`, plus `slider`, `bytes`, `duration`, `segmented`, `select`, `code`, `textarea`, `password`. |
| `group`, `order`, `advanced` | Section and position; advanced fields sit behind the section's own Advanced row. |
| `groups` (on the object) | Per section: `icon` (Lucide name, or `svgl:<logo>`), `description`, `docs`, `order`, `collapsed`. |
| `showIf` | `{ "field": value }`: `true`/`false` test truthiness, an array means any of. Hidden fields keep their value and are not validated. |
| `snap` / `multipleOf` | Slider step. |
| `docs` | A Learn more link; relative links resolve against `ui.docs.base_url`. |
| `addLabel` | While empty, show only an "add" link. |
