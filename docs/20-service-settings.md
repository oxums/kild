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
| `dockerfilePath` | Only with the Dockerfile builder; relative to the root directory. |
| `staticDir` | Only with the static builder: the folder served after the build. |
| `watchPaths` | Gitignore-style patterns. A push deploys only if it changes a matching file; empty deploys every push. |
| `skipBuilds` | Reuse the image when the same source was already built. |

### Builders

- **Auto-detect**: the Dockerfile if the repository has one, else buildpacks.
- **Dockerfile**: BuildKit builds `dockerfilePath`.
- **Buildpacks**: Cloud Native Buildpacks detect the language.
- **Static site**: serves `staticDir` with a small web server.
- **GitHub Actions artifact** (`actions`, D9): a workflow builds; Kild waits for its run on the pushed commit, downloads the artifact it uploaded (`ghArtifact`), and runs `ghExecutable` with `ghArgs` on `ghBaseImage`. `ghWorkflow` names the workflow file or name. Needs `b/gh` and the GitHub App.

### Watch paths

Same syntax as `.gitignore` (`/src/**`, `!docs/**`). Several lines can be pasted at once.

### Skipped builds

When a deployment's source (commit and root directory) matches an image already built, that image is reused.

## Deploy

| Field | Meaning |
|---|---|
| `startCommand` | Overrides the image's command. |
| `healthcheckPath` | A new deployment takes traffic once this answers 200. |
| `healthcheckTimeout` | Seconds to wait for that before the deployment fails (default 300). The fake pipeline fails a deployment whose simulated start takes longer. |
| `livenessChecks` | Keep calling the health check while running. |
| `livenessInterval`, `livenessThreshold` | How often, and after how many failures in a row it is restarted. |
| `restartPolicy` | `never`, `on-failure` (default) or `always`. |
| `restartMaxRetries` | With `on-failure`: give up after this many restarts. |

### Liveness checks

Without them the health check only gates a new deployment. With them it keeps running, and a service that stops answering `livenessThreshold` times in a row is restarted.

## Schedule

`cronSchedule` runs the service on a schedule instead of always on: five fields (minute, hour, day of month, month, weekday), in UTC, with lists, ranges, steps, names and `@hourly`/`@daily`/`@weekly`/`@monthly`/`@yearly`, as in crontab(5). When both day fields are set, a day matching either runs. The form shows the schedule in words and the next runs; the presets are `ui.forms.cron.presets`.

## Resources

`replicas`, `cpuLimit` (vCPU, in steps of 0.25), `memoryLimit` and `sleepWhenIdle`. The fake metrics never exceed the CPU and memory limits.

### Memory priority

`memoryPriority` (P2b): `auto` (the environment's `memory.priority.default`; previews take `memory.priority.preview`), `critical`, `normal` or `low`. It sets the workload's `oom_score_adj` (`memory.priority.<class>.oom_score_adj`, -900 / 0 / 800, as Kubernetes does for Guaranteed, Burstable and BestEffort pods) and protects part of its memory from reclaim with cgroup v2 `memory.low` (`memory.priority.<class>.protect_percent` of the limit, systemd's `MemoryLow`). When the host runs short (`/proc/meminfo` MemAvailable below `memory.pressure.available_percent`, or memory PSI "full" above `memory.pressure.psi_full_percent`, held for `memory.pressure.sustain`), Kild puts services to sleep in `memory.pressure.order` (over their limit first, then low, then normal; previews and the largest first inside a class; never critical services or cron jobs), one per `memory.pressure.cooldown`, and says why in the activity feed and a `memory.pressure` notification, like systemd-oomd. Kild itself keeps `memory.reserve.kild_oom_score_adj`.

### OOM kill threshold

`memoryKillThreshold` turns `memoryLimit` into a soft limit (cgroup v2 `memory.high`: over it the service is throttled and reclaimed, never killed) with a separate, higher kill line (`memory.max`) at `memoryKillAt`: `+25%` of the limit (default `memory.kill_at.default`) or a size like `1.5GiB`. `memory.oom.group` kills the whole workload at the kill line (`memory.oom_group`), so no half-dead process group is left. The card shows the throttled band, a `memory.over_limit` warning comes after `memory.over_limit.warn_after` above the soft limit, and a kill says "Killed: over the kill line". `memorySizeRuntimes` (on by default) sizes runtimes to the soft limit when their variable is not set: `GOMEMLIMIT` (`memory.runtime.go_percent`), `NODE_OPTIONS=--max-old-space-size` (`memory.runtime.node_percent`), `JAVA_TOOL_OPTIONS=-XX:MaxRAM`, `DOTNET_GCHeapHardLimit` (`memory.runtime.dotnet_percent`), plus `KILD_MEMORY_LIMIT` and `KILD_MEMORY_KILL_AT`. The backend capability is `memorySoftLimit`: c/container supports it on cgroup v2 with the memory controller; c/docker and cgroup v1 hosts do not, and the service keeps one hard limit at `memoryLimit` (the deployment log says so).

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
  { "kind": "generated", "host": "web-app-x7k2.kild.localhost", "port": 8080 },
  { "kind": "custom", "host": "api.example.com", "port": 8080 },
  { "kind": "tcp", "host": "tcp.kild.localhost", "port": 5432, "publicPort": 23817 }
]
```

Generated domains are `<service>-<random>.<ui.forms.domains.base>`. A custom domain needs a CNAME to the service's generated domain (ALIAS/ANAME at a root domain). Limits: `ui.forms.domains.max`, `max_custom`, `max_tcp`.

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
