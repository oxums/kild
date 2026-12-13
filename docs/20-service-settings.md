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

Services deployed from an image (not built from a repository) can follow the image's tag. Kild asks the image's registry which digest the tag points to (one HEAD request, free against Docker Hub's pull limit) every `autoupdate.interval` (6h), or on `imageUpdateSchedule` (cron, UTC; also the window auto mode deploys in).

| Field | Meaning |
|---|---|
| `imageUpdates` | `off` (default): keep the digest deployed. `notify`: say when the tag moves. `stage`: also pull the new image ahead so a deploy is instant. `auto`: deploy it. |
| `imageUpdateSchedule` | Cron for checks; empty: every `autoupdate.interval`. |
| `imageUpdateSoak` | Auto only: seconds the new deployment is watched (default 300). |
| `imageUpdateRollback` | Auto only: if it crashes while watched, roll back to the previous deployment and never apply that digest automatically again (default on). |

Updates deploy `image:tag@sha256:…`, so every deployment says exactly what ran. Kild follows the tag as written; following a semver range (`1.x` picking up `1.8.0`) is not in P2. Settings › Build cache › Image updates and `kild updates` show each service's state and history and can check, deploy or skip by hand.

## Backups

Databases: `off`, `daily` or `hourly` snapshots.

## Storage

Volumes: the size.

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
