# P3b build: audit, decisions, waves and builder briefs

How the P3b second wave ([15-roadmap.md](15-roadmap.md) "Second wave (P3b)", spec in [17-adopted-features.md](17-adopted-features.md)) is split between parallel agents working in one tree. Read `CLAUDE.md` first; its rules apply to everything. P3 ([28-p3-build.md](28-p3-build.md)) is built; everything here builds on it. The P3b items are independent of each other and none is an exit criterion, so any package can be cut or moved without touching the core.

This file is the plan, written on 2026-12-20 from a code audit and two research passes (design and backend engineering, the owner's rule of that day). Nothing in it is built yet. Decisions that change the API or the data model are D195 to D218 in [01-decisions.md](01-decisions.md), all marked Proposed until the owner answers the questions below and the builder of each package confirms them against the code.

## Owner questions

Each has a recommended default. A builder follows the default unless the owner answered otherwise.

| # | Question | Recommended default | Why it is yours |
|---|---|---|---|
| Q1 | 21 packages in 7 waves is about seven sessions of three agents. Cut or reorder anything? | Keep the order below. The last wave (`workspaces`, `forgebuild`, `waf`) is the one to cut first | Cost and product direction |
| Q2 | The scanner: Syft and Grype as helper binaries fetched on demand (about 150 MB of binaries and a vulnerability database of a few hundred MB, refreshed daily), or compiled in, or Trivy? | Helper binaries through `core/helpers`, pinned and checksummed, off until someone turns scanning on, with an offline mode | Disk and bandwidth on small servers |
| Q3 | GeoIP: MaxMind's free database needs an account and its licence forbids bundling. Admin supplies a file only, or also offer a one-click download of DB-IP Lite (CC BY 4.0, attribution shown in the UI)? | Admin-supplied path (`geoip.database.path`) plus the optional DB-IP Lite download, off by default | Licence and attribution |
| Q4 | `kild connect`: the spec says WireGuard on the agent for both modes. The no-privilege mode (chosen services as local ports) can ship on the SSH gateway's port forwarding that already exists, with no new dependency; the full tunnel needs WireGuard and, on Windows, the Wintun driver and admin rights | No-privilege mode on the SSH gateway now (TCP only), full tunnel over WireGuard for Linux and macOS in the same package, Windows full tunnel later | Product direction; a kernel driver on users' laptops |
| Q5 | `q/*` and `kv/*`: which stores ship? `q/nats` needs a new dependency (nats.go); go-redis is already in the binary | `q/builtin`, `kv/builtin`, `q/redis`, `kv/redis` now; `q/nats` later | Scope |
| Q6 | Chat: Discord and Slack can reach Kild through a public interactions URL (stateless, signed, no new dependency) or through outbound sockets (Discord Gateway, Slack Socket Mode) that also work behind NAT | Public interactions URL only; sockets later if someone needs them | Product direction; every instance needs its own Discord and Slack app |
| Q7 | WAF: Coraza with the OWASP Core Rule Set inspects request bodies, so it can only run inside `n/caddy` (the other routers ask Kild through an auth hook that never sees bodies). It adds roughly 10 to 15 MB to the `n-caddy` binary | Build it last, `n/caddy` only, detect-only by default; other routers show it as unavailable with the reason | Binary size, false positives |
| Q8 | `b/fj`: Forgejo's REST endpoints for Actions artifacts were found only in a mirror of pull request #12140, with no release number, and Gitea's differ by version | Build `b/gl` first; `b/fj` checks the server's API on connect, names the minimum version in its error, and stays behind `builders.fj.enabled` until verified against a real server | Risk of shipping something that fails on most servers |
| Q9 | `kild probe` (an uptime agent run somewhere else): build it now, or wait for the P4b fleet view where peers probe each other? | A small mode of the slim CLI now (`kild probe run`), pulling its checks with a probe token; peer probes wait for P4b | Scope |
| Q10 | Canary sizing: the new version starts with a share of the replicas (saves memory, default in Argo Rollouts with traffic routing) or with all of them (twice the memory during a rollout)? | Proportional, at least one replica, as the default of `release.canary.scale` | Memory on small servers |

## Audit: what exists today

Read from the code on 2026-12-20 (`c02b937e`). Done means usable end to end; partial means a base exists but the feature does not; missing means nothing beyond a mention.

| Roadmap row | Feature | State | What is there (file references) | What is missing |
|---|---|---|---|---|
| Deploying | Blue-green and canary | Missing | `Endpoint.weight` (`proto/kild/ingress/v1/ingress.proto:83`); `n/caddy` already emits `weighted_round_robin` when a weight is above 1 (`plugins/ingress/caddy/config.go:234-250`) and the template routers carry `Upstream.Weight` (`plugins/ingress/internal/tmpl/model.go:63,100`); every caller sets weight 1 (`core/deploy/routes.go:276-285`). Sticky and weighted are exclusive in `config.go:247-250` | `strategy`, the rollout state machine, analysis, the split between deployments, `weighted_backends`, all UI |
| Deploying | Base image watch | Missing | The update engine has two sources, image and template (`core/autoupdate/track.go:42-43`); `b/dockerfile` reads base images for detection only (`plugins/builder/dockerfile/dockerfile.go:163-214`) | Recording base digests, the third source |
| Access | Access policies | Missing | Related only: the maintenance bypass cookie (`Maintenance` in `ingress.proto`), the D97 decision service the template routers ask (`plugins/ingress/internal/tmpl/responder.go`) | Everything |
| Access | `kild connect` | Missing | Related only: WireGuard egress paths in `net/bridge` (`plugins/network/bridge/dataplane_egress_linux.go`), SSH port forwarding (`core/sshgw/forward.go`, `sdk/go/portfwd`) | Everything |
| Access | Temporary share links | Missing | Nothing | Everything |
| Access | Firewall and rate limits, challenge and rate-limit actions | Missing | `HttpRoute.rate_limit_rps` (`ingress.proto:168`) and `Capabilities.rate_limits` (`:52`) are declared; only the fake sets the capability (`plugins/ingress/fake/fake.go:347`) and nothing reads the field. `core/router/rules.go:313` refuses both actions ("come later"). `country` is a rule field (`rules.go:88`) and the evaluator takes one (`eval.go:30`), but `n/caddy` leaves it out (`plugins/ingress/caddy/rules.go`, "no GeoIP: country is P3b") | The two actions, counters, GeoIP, bot rules, request limits, Coraza |
| Access | Challenges through Cap | Missing | Nothing | Everything |
| Access | `dns/*` | Missing | libdns is only an indirect dependency (`go.mod:147`); `TlsPolicy.dns_provider` exists (`ingress.proto:90`) and nothing sets it | The kind, the contract, five components, the domain flow |
| Insight | Router analytics | Missing | Access log entries (`ingress.proto:382-399`: no referrer, no country); request metrics pre-aggregated per service (`core/telemetry/requests.go`) | Rollups, visitors, filters and presets (D38), the page |
| Insight | Right-sizing | Missing | Limits and usage are queryable (D169) | Suggestions, the stage action |
| Insight | Uptime checks and status pages | Mostly done | HTTP checks with status, keyword and latency (`core/monitors/eval.go:474-512`); the status page with history, incidents, maintenance and an Atom feed (`core/statuspage/`, D187 to D190) | TCP, DNS and certificate-expiry checks; email and webhook subscriptions; a custom domain; the access-policy mode; static publishing; `kild probe` |
| Insight | Saved queries and log-based metrics | Partial | Saved queries live in the browser's localStorage only (`web/src/explorer/Explorer.tsx:42,152-156`); a `logs` monitor alerts on counts and stores no metric | Server-side saved queries, sharing, pinning, log-based metrics |
| Insight | Capacity planner | Missing | Platform and host numbers (`core/api/platform_metrics.go`, D169) | The per-node view, "will it fit", disk forecast |
| Security | Image vulnerability scan | Missing | `BuildResult.sbom` bytes and the `sbom` capability (`proto/kild/builder/v1/builder.proto:40,180`); nothing in the core reads them | Everything |
| Security | Secret rotation | Partial | Master key rotation (`core/secrets/rotate.go`); rotate endpoints for tokens, bucket keys and webhook secrets | The `random`, `database` and `hook` rotators, schedules, age warnings |
| Build | Tool caches | Missing | The capability flag `tool_caches` ("blob Get/Put/Stat (P3b)") in `proto/kild/buildcache/v1` | The blob RPCs, the gateway, every adapter, `kild cache env`, `kild cacheprog` |
| Build | `b/gl`, `b/fj` | Missing | The artifact-to-image code is already separate from GitHub's API code (`plugins/builder/gh/artifact/`: archive, elf, image, registry) | Both builders; moving `artifact` to a shared path |
| Developer tools | Dev workspaces | Partial base | Coding workspaces on sandboxes (`core/coding/coding.go`), the VS Code web editor (D144, D167), the SSH gateway | A workspace without an agent, `devcontainer.json`, prebuilds, idle stop for people, per-user quotas, owner-only preview URLs |
| Developer tools | Inbound webhook inspector | Missing | Outbound webhooks and `kild webhooks listen` (`cmd/kild/webhooks.go:595`) | Recording, replay, capture URLs |
| Developer tools | `chat/*` | Missing | Slack and Discord are one-way notification channel types through incoming webhooks (`core/notify/channel.go:23-24`) | The kind, commands, interactions, identity linking |
| Resources | Static sites | Missing | Nothing | Everything |
| Resources | Queues `q/*` | Partial base | The table-backed queue behind an interface (`core/queue/queue.go`, migration 00009) with function queue triggers | The kind, the queue resource, per-project storage, the data API, clients, the dashboard |
| Resources | Key-value `kv/*` | Missing | Nothing | Everything |
| Templates | Bundled template browser | Mostly done | 85 bundled templates (`templates/*.yaml`), the catalog (`core/templates/catalog.go`), list and get (`core/api/ops_templates.go:246,278`), a gallery with search and categories inside the Add picker (`web/src/templates/Gallery.tsx`) | A hub page of its own with tag filters and deep links; the single bundled JSON index |
| Templates | Generate a template from a project | Missing | `core/templates/generate.go` is the `x-kild.generate` values, unrelated | Everything |

## Waves

The owner's machine runs about three agents at once. A wave starts when the one before it is merged and green. Inside a wave the packages touch different packages and files; the seams they share are fixed in the next section.

| Wave | Package | One line | Depends on |
|---|---|---|---|
| 1 | `release` | Blue-green and canary: the split between two deployments, the rollout state machine, analysis, promote and abort | none |
| 1 | `gate` | Rate-limit and challenge actions, Cap, GeoIP, bot and address presets, request limits: the edge gate every router runs | none |
| 1 | `scan` | Image scan (SBOM, findings, policy, daily re-check) and base image watch | none |
| 2 | `access` | Access policies per service and temporary share links | `gate` |
| 2 | `analytics` | Router analytics with counting filters and presets; builds the per-project data files | `gate` (GeoIP, bot lists) |
| 2 | `toolcache` | Blob RPCs on `bc`, the cache gateway, tool adapters, `kild cache env`, `kild cacheprog` | none |
| 3 | `dns` | The `dns/*` kind over libdns: records with no copy and paste, wildcard certificates, own-zone automatic domains | none |
| 3 | `queues` | The `q/*` kind, queue resources, the data API and its scoped tokens; function triggers move onto it | `analytics` (data files) |
| 3 | `rotation` | Secret rotators `random`, `database`, `hook`, schedules, age warnings | none |
| 4 | `kv` | The `kv/*` kind and KV resources on the same data API | `queues` |
| 4 | `static` | Static site resources: content-addressed file sets, instant rollback, `_redirects` and `_headers` | none |
| 4 | `chat` | The `chat/*` kind with Discord and Slack: commands, approvals, identity linking, notifications | none |
| 5 | `connect` | `kild connect`: local ports without privileges, full tunnel over WireGuard | none |
| 5 | `inspector` | Inbound webhook inspector: record, replay, capture URLs | `analytics` (data files) |
| 5 | `insight` | Right-sizing suggestions and the capacity planner | none |
| 6 | `queries` | Saved queries on the server and log-based metrics | none |
| 6 | `uptime` | TCP, DNS and certificate checks; status page subscriptions, custom domain, static publishing; `kild probe` | `access` (policy mode), `dns` (optional) |
| 6 | `templates` | The template hub page and "generate a template from a project" | none |
| 7 | `workspaces` | Dev workspaces: `devcontainer.json`, prebuilds, idle stop, quotas | none |
| 7 | `forgebuild` | `b/gl` and `b/fj` on the shared artifact package | none |
| 7 | `waf` | Coraza with the Core Rule Set inside `n/caddy` | `gate` |

Waves 5 to 7 hold no dependency on each other beyond the column above, so the lead may reorder them.

## Shared rules and seams

Everything in [28-p3-build.md](28-p3-build.md) "Owners", "Generated code" and "Process" still holds: each agent builds its features end to end (component, server, Huma API with token auth, live topics, CLI, UI, docs page under `site/`, parity rows in `test/parity/checklist.json` plus a `p3b_<package>_test.go`); new code goes in new packages and new files; every new component ships with its fake and passes its kind's conformance suite; shared files are added to, never rewritten. Three things are new.

**Two research passes and an edge-case list (owner, 2026-12-20).** Each brief below carries its design research, its engineering research and a numbered edge-case list. The builder re-checks the cited sources, adds what it finds, writes one test per edge case (the name is given) and lists in the commit message the sources it used and which cases it could not pin. A package is not done while a listed case has no test and no written reason.

**Commits.** Agents share one git index: `git add <your paths>` then `git commit -F - -- <your paths>`, never a bare commit. No Co-Authored-By line and no AI attribution. No em dashes anywhere.

**Checks.** No test or lint runs while working; compile only what you touched. Once at the end, through `sh scripts/heavy.sh`: the targeted tests for the package, `bunx tsc -b` and the package's vitest files in `web/`, and the parity rows. No demo runs, no WSL, no e2e, no real third-party accounts: fakes and recorded fixtures only. Report what was not verified, and add it to "Facts to verify" in [01-decisions.md](01-decisions.md).

### Fixed numbers and names

Take the next free number at the moment of writing for decisions (D219 is the next) and goose migrations (00013 is the next; SQLite, Postgres and MySQL together). The field numbers below are reserved so two packages in one wave never collide.

| Where | Reserved | For |
|---|---|---|
| `ingress.v1 Capabilities` | 16 `weighted_backends`, 17 `split_sticky` | `release` |
| | 18 `gate` (runs `core/router/gate`) | `gate` |
| | 19 `access` | `access` |
| | 20 `waf` | `waf` |
| `ingress.v1 HttpRoute` | 25 `split` (message `Split`) | `release` |
| | 26 `gate_json`, 27 `max_body_bytes` | `gate` |
| | 28 `access_json` | `access` |
| | 29 `waf_json` | `waf` |
| `ingress.v1 AccessLogEntry` | 17 `referer` | `analytics` |
| | 18 `country`, 19 `gate` (what the gate did: `rate_limited`, `challenged`, `cleared`, `denied`, `waf`) | `gate` |
| `ingress.v1 TlsPolicy` | 6 `dns_component`, 7 `dns_config_json`, 8 `dns_wildcards`, 9 `dns_propagation_timeout_ms` | `dns` |
| `builder.v1 BuildResult` | 14 `base_images` | `scan` |
| `buildcache.v1` | rpcs `BlobGet`, `BlobPut`, `BlobStat`, `BlobDelete` | `toolcache` |
| New contracts | `proto/kild/dns/v1`, `chat/v1`, `queue/v1`, `kv/v1`; `component.Supported` gains `dns`, `chat`, `queue`, `kv` | `dns`, `chat`, `queues`, `kv` |
| `domain.ResourceKinds` | `queue` (wave 3), `kv`, `static` (wave 4) | `queues`, `kv`, `static` |
| Router rule actions | `rate_limit`, `challenge` appended to `core/router.Actions` | `gate` |
| Update sources | `SourceBase = "base"` in `core/autoupdate/track.go` | `scan` |

### Seams

- **The edge gate (D197).** `gate` owns `core/router/gate/`: a pure package (no store, no network) that takes a route's compiled gate config and a request and answers pass, 429, challenge, deny or sign in. `n/caddy` runs it as its own handler module, the template routers through the D97 decision service; `access` and `waf` add checks to it and never add a second hook. Order at the router, fixed: trusted client address, router rules (rate limit and challenge are rule actions, in rule order), the WAF rule set, the access policy, wake-on-request, the service.
- **The reserved path (D197).** `gate` owns `/.kild/` (setting `router.reserved_path`) on every gated host: routers send it to the core, before any rule, and only on hosts that have a gate, a policy or a share link. `gate` serves `/.kild/challenge`, `access` serves `/.kild/access/*`. Nothing else uses the prefix without a line in this file.
- **Signed cookies (D197).** One helper in `core/router/gate/cookie.go`: payload, expiry, key id, HMAC-SHA256, two keys accepted during rotation, constant-time compare. Clearance, access sessions and share-link passes all use it. Keys are per project, sealed with the project's key (`core/secrets`), and reach routers only inside `gate_json` or `access_json` over the component socket.
- **GeoIP and bot lists.** `gate` owns `core/geoip/` (MMDB reader, hot reload) and `core/router/bots/` (the versioned preset bundles of D38: user agents and published address ranges). `analytics` reads both and adds no lists of its own.
- **Per-project data files (D202).** `analytics` owns `core/projdb/`: SQLite files outside the system database, at `<data>/appdata/<project id>/<name>.db` (WAL, one writer per file, a bounded cache of open handles, its own migration list per name, `VACUUM INTO` for backups, a size quota per file). `queues`, `kv` and `inspector` use it and add nothing to the system schema. Application traffic never runs a query on the system database.
- **The data API (D207).** `queues` owns `core/dataapi/`: the mount `/v1/data/`, the resource token (short, scoped to one resource and a set of verbs, injected by the canvas edge, checked without a store read), per-token rate limits and body limits. `kv` registers its routes there.
- **Deploy gates.** `scan` adds its verdict behind `Gates.Check` (`core/gates/check.go:67`); `release` asks `Gates.Check` once, before the first step. Nothing re-implements a gate.
- **The update engine.** `scan` adds the `base` source to `core/autoupdate`; `rotation` redeploys dependents through the deploy engine in dependency order (`core/deploy/deps.go`), never by its own loop.
- **Saved queries in analysis.** `release` takes an inline query (the query language, D155). In wave 6 `queries` registers a resolver so an analysis may name a saved query by id; one line in `cmd/kild/server.go`.
- **Notifications, audit, flags.** Notifications through `core/notify` (and, from wave 4, every `chat/*` instance is a channel there); every dangerous or access-related action in `core/audit`; every new surface behind a platform flag in `core/flags` named after its package (`features.release`, `features.gate` and so on), on by default unless the brief says otherwise.
- **Theme and motion.** Tokens only. Read `.claude/skills/` (`emil-design-eng`, `animate`, `fix-layout-shift`, `vercel-react-best-practices`) before UI work. Spinners from the table in `CLAUDE.md`. Reserve space for everything that loads.
- **Settings.** Every number in a brief is a config entry with the default shown, scoped as the neighbouring settings are. After adding entries: `bun run gen:settings` in `web/` and `go run ./cmd/kild gen-docs`.

## Builder briefs

Each brief is ready to paste to a builder together with `CLAUDE.md`, the rules file and the three sections above. Source tags in square brackets are listed under "Sources" at the end. "Pins" names the test that fixes a case; put it in the package's own `_test.go` unless a file is named.

### Wave 1

#### `release`: blue-green and canary releases (D196)

**Scope.** `strategy: rolling | blue-green | canary` per service, default rolling. HTTP services get all three; TCP and UDP ports get blue-green only; functions, crons and serverless (wake-on-request) services stay rolling and say why.

**Owns.** New `core/deploy/release*.go` (state machine, analysis, split), new `core/api/ops_release*.go`, `web/src/release/`, `plugins/ingress/caddy/split.go` (new) plus the upstream part of `config.go`, new `split.go` in `plugins/ingress/internal/tmpl/` and the three template routers' templates, the fake's split. One-line seams in `core/deploy/routes.go`, `run.go` (cutover) and `core/gates`.

**Design.** Settings, Deploy: a segmented control Rolling, Blue-green, Canary; an unavailable strategy is dimmed with the reason ("n/ts cannot split traffic"). Canary steps are rows of weight and "for 10 min" or "until approved", with two presets (5, 25, 50, 100 and 10, 50, 100) taken from Argo Rollouts' examples [argo-canary]. The deployment page shows a rollout bar: steps, the live weight, canary and stable side by side for each analysis metric with a pass, fail or "not enough traffic" chip, and Promote, Promote fully, Pause and Abort (Abort and any production switch ask first). Blue-green shows a private preview URL chip, Switch traffic, and Switch back with a countdown while the old set is kept. The same actions sit in the service card's context menu, the CLI (`kild release status|promote|pause|abort`), MCP and chat. A notice says both versions share one database during a canary (spec). References: Argo Rollouts' dashboard and kubectl plugin [argo-canary], Flagger's webhooks and metric checks [flagger], Vercel's rolling releases and instant rollback [vercel].

**Engineering.**
- The split is route data, not endpoint weights: `HttpRoute.split = { groups: [{deployment_id, permille}], sticky: {cookie, max_age_s}, header: {name, value} }`. A router picks the group first and an endpoint inside it second, so replica counts never skew the share [argo-spec]. `n/caddy` gets a small handler (`kild_split`) that reads the header, then the cookie, then draws by weight, sets the cookie when sticky, and names the group for the proxy step; nginx uses `split_clients`, Traefik weighted services, Envoy `weighted_clusters` [nginx-split][traefik-wrr][envoy-weighted]. Capabilities `weighted_backends` and `split_sticky`; a strategy the bound router cannot run is refused when the change is staged.
- The rollout is a record (`rollout`, id = deployment id): strategy, steps, step index, step start (wall time), weight, state (`progressing`, `paused`, `waiting`, `promoting`, `aborting`, `done`, `aborted`), analysis runs, and a generation. Every transition is a compare-and-swap on the generation inside one store transaction; step timers are jobs with `UniqueKey rollout:<id>:<step>` at the step's end time, so a restart resumes and a double run is a no-op (`core/jobs`).
- Order on promote: bring the canary up and healthy, apply the split, wait, analyse, raise. Order on abort: apply weight 0, wait for the router's applied generation, then stop the canary (the existing drain). Never the other way round.
- Analysis runs in the background from a chosen step [argo-canary]: error rate, a latency percentile, restart count, or a query in the query language (D155), each compared between canary and stable over the same window, with an absolute ceiling as an option. Data comes from the http log stream grouped by `deployment_id` (already on every access line), one query per metric per run. Fewer canary requests than `release.analysis.min_requests` is inconclusive, never a pass: the step is extended up to `release.analysis.inconclusive_limit`, then `on_inconclusive` applies.
- Blue-green: the new set starts at full size with weight 0 and a preview host; the switch is one split change to 1000; the old set is drained by a job at `keep` after the switch.
- Canary replicas follow `release.canary.scale` (Q10). The pre-deploy command runs once, before the first step.

**API and data.** Service config gains `release: {strategy, steps[], analysis[], onFailure, sticky, header, blueGreen{keep, autoSwitch, preview}}` (staged, in the IaC file). `GET /v1/deployments/{id}/rollout`, `POST .../rollout/{promote|promote-full|pause|resume|abort|switch|switch-back}`; live topic `rollout.<deployment id>`. Records only, no migration.

**Settings.** `release.steps.max` 20; `release.step.min_duration` 10 s; `release.analysis.interval` 60 s; `release.analysis.min_requests` 50; `release.analysis.inconclusive_limit` 30 min; `release.on_inconclusive` pause; `release.gate.timeout` 24 h; `release.on_new_deploy` supersede; `release.canary.scale` proportional; `release.bluegreen.keep` 1 h; `release.sticky.cookie` `kild_release`; `release.sticky.max_age` 1 h.

**Edge cases.**
1. The server restarts in the middle of a step: the timer continues from the stored start, it never starts over. Pins `TestRolloutResumesAfterRestart`.
2. A step job runs twice: the second sees a newer generation and does nothing. Pins `TestRolloutAdvanceIdempotent`.
3. The canary crashes at a step: weight goes to 0 before anything is stopped. Pins `TestAbortZeroesWeightFirst`.
4. The router refuses or times out on a split change: the step does not advance, the change is retried with backoff, and the page says what failed, why and how to fix it. Pins `TestSplitApplyFailureKeepsStep`.
5. No traffic in the window: inconclusive. Pins `TestAnalysisInconclusiveOnLowTraffic`.
6. Stable is itself failing: the canary fails only when it is worse than stable by the threshold. Pins `TestAnalysisRelativeToStable`.
7. A new deploy during a rollout: the running one is aborted to weight 0 and the new one starts from stable (`release.on_new_deploy`). Pins `TestNewDeploySupersedes`.
8. A manual gate nobody answers: after `release.gate.timeout` the failure action runs, with a notice before. Pins `TestGateTimeout`.
9. A router without the capability, or a package built before it: refused at stage with the capability's name. Pins `TestStrategyNeedsCapability`.
10. A visitor pinned by cookie to a canary that was aborted: the unknown group falls back to stable and the cookie is cleared. Pins `TestStickyUnknownGroup`.
11. The tester header at weight 0: reaches the canary while it exists, is ignored once it is gone. Pins `TestHeaderOverride`.
12. Switch back after the old set was drained: refused, with "the old version was removed at 14:02; roll back instead" and the rollback action. Pins `TestSwitchBackAfterDrain`.
13. Replicas change during a rollout: both groups resize, the share stays. Pins `TestScaleDuringRollout`.
14. The environment sleeps or is deleted during a rollout: the rollout ends as aborted and no canary is left running. Pins `TestSleepAbortsRollout`.
15. The clock jumps back: remaining time is never negative and a step is never shorter than its duration. Pins `TestStepClockSkew`.
16. Steps out of range, more than the maximum, or shorter than the minimum: refused at stage, field by field. Pins `TestStepsValidation`.
17. An older document with no `release`: rolling. Pins `TestDefaultRolling`.
18. Long-lived connections (WebSocket) at abort: they end at the existing drain deadline. Pins `TestAbortDrainsConnections`.
19. Serverless mode with canary: refused at stage with the reason. Pins `TestCanaryNeedsAlwaysOn`.
20. A freeze window opens during a rollout: running steps finish, a new rollout cannot start. Pins `TestFreezeDuringRollout`.

**Cite in commits.** [argo-canary] [argo-spec] [flagger] [caddy-rp] [nginx-split] [traefik-wrr] [envoy-weighted] [vercel].

**Exit checks.** A fake-router parity test walks a three-step canary to done and another to an automatic abort; the conformance suite for `ingress` gains split scenarios and `n/caddy`, the three template routers and the fake pass; `kild plan` is empty after `kild pull` on a project with a canary.

#### `gate`: rate limits, challenges through Cap, firewall presets (D197, D198, D200)

**Scope.** The router rule actions `rate_limit` and `challenge`; the edge gate package every later access feature plugs into; Cap as the challenge provider with the bundled `cap` template; GeoIP for the `country` field; bot, address and country presets that insert ordinary rules; per-route request body limit. Coraza is the `waf` package.

**Owns.** New `core/router/gate/`, `core/geoip/`, `core/router/bots/`, `core/challenge/`, new `core/api/ops_gate*.go`, `plugins/ingress/caddy/gate.go` (new handler module), `plugins/ingress/internal/tmpl/gate.go` (new, called from `responder.go`), `templates/cap.yaml`, new files in `web/src/router/`. Appends two actions in `core/router/rules.go` and removes the "come later" refusal.

**Design.** Two new action cards in the rules editor. Rate limit: "Allow [100] requests per [minute] per [client address], burst [20]. When over: [Reject with 429 | Challenge | Slow down]". Challenge: mode (automatic or a visible checkbox), clearance lifetime, "tie to the client address". With no Cap linked the card offers "Deploy a Cap instance" and wires it in one step (spec). "Try a request" says which bucket a request would count against. A Firewall section holds presets that add normal rules (block these countries, allow only these addresses, block known bad bots, limit request size), so there is still one mechanism. The editor warns when a challenge covers a path that looks like an API. References: Cloudflare's rate limiting rules and custom rules builder [cf-rules], Vercel's firewall rules [vercel], the IETF `RateLimit` header fields [ietf-ratelimit].

**Engineering.**
- `core/router/gate` is pure: `Decide(cfg, req, now) Decision`. `n/caddy` runs it as a handler placed at the rule's position in the compiled subroute; the template routers call it from the D97 decision service, whose non-2xx answers already reach the client.
- Rate limiting is GCRA: one stored time per key, no background refill, exact burst handling [gcra-brandur][gcra-wiki]. Keys live in a sharded map in the router process, capped (`gate.rate.max_keys`), swept when expired. Over the cap a new key is allowed and counted in a metric, so an attack cannot exhaust memory. Keys: client address (IPv6 grouped by `/64`), a header's value (hashed), or a token. Counters are kept across `ApplyRoutes` for a rule whose id and parameters did not change, and reset on a router restart (documented). Answers carry `Retry-After` and the `RateLimit` fields. "Slow down" waits at most `gate.rate.max_delay` and at most `gate.rate.max_delayed` requests at once, then rejects.
- Challenge: a request without a valid clearance cookie gets, if it is a browser page load (`core/router.IsBrowser`), a redirect to `/.kild/challenge?rd=<path>`; anything else gets 403 with `X-Kild-Challenge: required`. The core serves the page with Cap's widget, verifies the token by `POST <cap>/<site key>/siteverify` with the secret over the private network [cap], sets the signed cookie and returns to `rd` (same host, a path only). A nonce cookie set with the page binds the verification to that browser.
- Cap down: `challenge.on_unreachable` allow (default, with one alert) or block; a circuit breaker stops every request from waiting for the timeout.
- Provider binding: a record `challenge.provider` at instance, workspace or project scope (a Cap deployed by Kild, by resource id, or a URL with keys, the secret sealed). One site key per project; a key per service only if Cap's API is confirmed to create one (fact to verify).
- GeoIP: `core/geoip` opens the admin's MMDB (`geoip.database.path`, optional ASN file), reloads when the file changes and keeps the old reader if the new file is bad. The router's gate resolves the country and writes it to the access line (`country`), which is what gives analytics its countries.
- Request body limit: `HttpRoute.max_body_bytes`, compiled to each router's own limit.

**API and data.** Rule actions: `{type: "rate_limit", key, rate, per, burst, over: reject|challenge|delay, status}` and `{type: "challenge", mode, clearance, bindAddress}`. `GET/PUT /v1/{scope}/challenge-provider`, `POST /v1/challenge-provider/test`, `GET /v1/geoip/status`. Records only.

**Settings.** `router.reserved_path` `/.kild`; `gate.rate.max_keys` 100000; `gate.rate.ipv6_prefix` 64; `gate.rate.max_delay` 2 s; `gate.rate.max_delayed` 256; `challenge.clearance` 12 h; `challenge.verify_timeout` 3 s; `challenge.on_unreachable` allow; `challenge.breaker.failures` 5; `challenge.breaker.cooldown` 30 s; `geoip.database.path` empty; `geoip.asn.path` empty; `router.body.max_bytes` 0 (no limit of Kild's own).

**Edge cases.**
1. Exactly at the burst, one over, and after one emission interval: a table test on a fake clock. Pins `TestGCRATable`.
2. The wall clock goes back: the limiter uses the monotonic clock. Pins `TestGCRAMonotonic`.
3. The key map is full: new keys pass and are counted; memory stays bounded. Pins `TestKeyCapFailsOpen`.
4. IPv6 clients moving inside one `/64`: one bucket. Pins `TestIPv6Prefix`.
5. `X-Forwarded-For` from a peer that is not a trusted proxy: ignored. Pins `TestKeyIgnoresUntrustedForwarded`.
6. The key header is missing: the client address is the key. Pins `TestHeaderKeyFallback`.
7. `ApplyRoutes` with unchanged rules: counters survive. Pins `TestApplyKeepsCounters`.
8. A browser that refuses cookies: the page says cookies are needed instead of looping. Pins `TestChallengeNoLoop`.
9. `rd=//evil.example` or an absolute URL: replaced by `/`. Pins `TestChallengeRedirectSafe`.
10. Cap unreachable: pass, one alert, breaker opens and closes. Pins `TestCapBreaker`.
11. Cap answers `success: false`, or a token is replayed from another browser: refused with a retry. Pins `TestChallengeNonce`.
12. Key rotation: cookies signed with the previous key are valid until they expire. Pins `TestCookieKeyRotation`.
13. A program on a challenged route: 403, the header, JSON when it accepts JSON. Pins `TestChallengeNonBrowser`.
14. The MMDB is missing: `country` rules are refused at stage with the setting to set. It is replaced by a broken file while running: the old reader stays and the page reports it. Pins `TestGeoIPMissing`, `TestGeoIPReloadKeepsOld`.
15. A router that lacks the action: refused at stage. Pins `TestActionNeedsCapability`.
16. More delayed requests than the cap: 429. Pins `TestDelayCap`.
17. `/.kild/` on a host with no gate: the router's 404, the core is not reachable there. A user rule matching `/.kild/*`: never evaluated. Pins `TestReservedPath`.
18. Clearance tied to the address and the visitor changes network: challenged again. Pins `TestClearanceBoundAddress`.
19. A rule set with only non-terminal rules before a rate limit: later rules see the request the earlier ones left. Pins `TestRateLimitOrder`.
20. Documents from before: unchanged; `rate_limit_rps` stays unused. Pins `TestOldRulesUnchanged`.

**Cite in commits.** [gcra-brandur] [gcra-wiki] [cap] [cf-rules] [ietf-ratelimit] [maxmind] [dbip].

**Exit checks.** `n/caddy` (in-process, as `TestRulesServe` does), the three template routers and the fake pass new conformance scenarios for both actions; a parity test deploys the `cap` template against a fake Cap and clears a challenge.

#### `scan`: image vulnerability scan and base image watch (D203, D204)

**Scope.** After each build or pull: a bill of materials, a scan, results on the deployment, a per-project policy with expiring ignores, a daily re-check without rescanning images, SPDX and CycloneDX export. Base image watch as the update engine's third source.

**Owns.** New `core/scan/`, new `core/api/ops_scan*.go`, `web/src/scan/`, helper manifest entries in `core/helpers`, `base` source files in `core/autoupdate/` (new files), `base_images` in `plugins/builder/dockerfile/` (additive). One-line seams in `core/build`, `core/gates/check.go`.

**Design.** The deployment page gains Security: severity chips, a table (package, version, fixed in, advisory link) with "fixable only", and Ignore in the row's context menu (a reason and an expiry date are required). A shield on the service card when findings reach the policy's severity. Project settings, Security: ignore, warn or block, the severity, export buttons. A scan that could not run says so; it is never shown as clean. Base images: the build summary names the base and its digest, and a moved base shows as a card in the existing Updates tab. References: Docker Scout's image view [docker-scout], GitHub's Dependabot alert dismissal with a reason, Harbor's scan results, AWS Inspector's "fix available" filter.

**Engineering.**
- `scan.Scanner` is an interface: `SBOM(image)`, `Match(sbom)`, `UpdateDB()`. The first implementation runs Syft and Grype as child processes fetched by `core/helpers` (pinned, checksummed), with a timeout, a memory ceiling and no network during a match; Grype reads a stored SBOM without the image (`grype sbom:<file>`) [grype][grype-targets]. A builder that returned `BuildResult.sbom` skips Syft [buildkit-sbom].
- One job per image digest (`UniqueKey scan:<digest>`), one scan at a time on the instance. Results are keyed by digest, so five services on one image share one scan.
- The SBOM is stored next to the image in the embedded registry as an OCI artifact that refers to it [oci-referrers], so it is collected with the image. The report is a record (`scan.report`, id = digest) with exact counts and at most `scan.report.max_findings` rows.
- The daily job updates the database (resume, checksum, disk check; offline keeps the old one and shows its age), re-matches every digest an active deployment uses, and notifies once per project and day about new findings.
- Policy `block` goes through `Gates.Check`: a deployment waits while its image is being scanned, up to `scan.gate.timeout`, then `scan.gate.on_timeout` applies. A rollback is never blocked: it warns.
- Base image watch: `b/dockerfile` reports every `FROM` it resolved, with digests, in `BuildResult.base_images`. The `base` source asks the registry for each distinct reference's digest with a manifest HEAD [diun], once per `updates.base.interval`, jittered, honouring 429. A moved digest follows the service's update policy: notify, stage, or rebuild with the same safety steps as any update (spec) [renovate-docker].

**API and data.** `GET /v1/deployments/{id}/scan`, `GET /v1/images/{digest}/sbom?format=spdx|cyclonedx`, `POST /v1/deployments/{id}/scan` (run again), `GET/POST/DELETE /v1/projects/{id}/scan/ignores`. Records `scan.report`, `scan.ignore`. Config entries `scan.policy` and `scan.policy.severity` at project scope.

**Settings.** `scan.enabled` off; `scan.policy` warn; `scan.policy.severity` high; `scan.concurrency` 1; `scan.timeout` 10 min; `scan.memory.max` 1 GiB; `scan.image.max_bytes` 10 GiB; `scan.report.max_findings` 2000; `scan.db.interval` 24 h; `scan.db.max_age_warn` 7 d; `scan.gate.timeout` 10 min; `scan.gate.on_timeout` allow; `updates.base.interval` 6 h; `updates.base.enabled` on.

**Edge cases.**
1. The scanner is not installed, or there is no internet: the scan is `unavailable` with the command that fetches it and the offline path; no deploy fails for it. Pins `TestScanUnavailableNeverFailsDeploy`.
2. One digest on five services: one scan. Pins `TestScanOncePerDigest`.
3. A restart during a scan: the job runs again and cleans its temporary files first. Pins `TestScanRerunCleans`.
4. A database download is cut or corrupt: the old database stays. Pins `TestDBUpdateKeepsOld`.
5. Low disk: the update is skipped with the space needed and the space free. Pins `TestDBUpdateDiskCheck`.
6. Fifty thousand findings: rows capped, counts exact, the page says it is cut. Pins `TestReportCap`.
7. An ignore passes its expiry: the finding counts again. Pins `TestIgnoreExpires`.
8. Policy block and an advisory published after the deploy: the running deployment stays, the next deploy is blocked, a rollback is allowed with a warning. Pins `TestRollbackBypassesScanGate`.
9. A multi-architecture image: the platform that is deployed is scanned. Pins `TestScanPlatform`.
10. An image with no package database (scratch, distroless): "nothing to scan", not clean. Pins `TestScanEmpty`.
11. The scanner's output changes shape after a version bump: the scan fails with the version in its message; golden files guard the parser. Pins `TestParseGrypeGolden`.
12. An image over the size limit, or a scan over its time or memory: skipped with the setting to raise. Pins `TestScanLimits`.
13. A base tag moves and moves back, or the registry repeats itself: one notice per reference and digest. Pins `TestBaseWatchDedupe`.
14. `FROM scratch`, a stage alias, an `ARG` in the reference, no tag: aliases and scratch are skipped, defaults of `ARG` are applied, no tag means `latest`. Pins `TestBaseRefs`.
15. The registry answers 429 or times out: backoff, no notice. Pins `TestBaseWatchBackoff`.
16. A base pinned by digest: never reported as moved. Pins `TestBasePinned`.
17. A rebuild for a moved base fails: that digest goes on the skip list and is not retried in a loop. Pins `TestBaseRebuildNoLoop`.
18. Deployments built before this: no base record, the watch starts at the next build. Pins `TestBaseWatchOldDeployments`.

**Cite in commits.** [grype] [grype-targets] [buildkit-sbom] [oci-referrers] [diun] [renovate-docker] [docker-scout].

**Exit checks.** A parity test with a fake scanner covers warn, block, ignore and rollback; a second moves a base digest on a fake registry and gets a staged update.

### Wave 2

#### `access`: access policies and temporary share links (D199)

**Scope.** Optional sign-in in front of a service, enforced at the router: shared password, emailed code, Kild account, single sign-on, Tailscale identity, address allow-list, bearer token for machines; scope by service, domain or path; bypass paths; sessions; signed identity headers; a project default. Temporary share links for private services and ports.

**Owns.** New `core/access/`, `core/share/`, new files in `core/router/gate/` (the access check), new `core/api/ops_access*.go`, `ops_share*.go`, `web/src/access/`, `cmd/kild` `share` commands. Seam in `core/router/edge` (extra hosts for share links).

**Design.** Settings, Access: "Who can open this service?" Public or Protected; methods as cards that can be combined; scope and bypass paths with suggestions (`/healthz`, `/webhooks/*`); session length. The sign-in page is one compact card with the service's name and icon, themed through the custom page mechanism. A project default ("every PR preview needs a Kild login"). Share: a button and a context menu entry on any service or port, a small dialog (lifetime, optional password, optional use limit), the URL copied with a toast, and a list with a countdown, Extend and Revoke. `kild share <service> [--port] [--for 1h] [--password] [--uses 3]`. References: Cloudflare Access [cf-access], Vercel's deployment protection (password, account, trusted addresses, a bypass secret for automation) [vercel], oauth2-proxy with nginx `auth_request` [oauth2-proxy], ngrok and Vercel shareable links.

**Engineering.**
- The policy is service config (`access`), compiled to `access_json` on the route: scopes, bypass patterns, methods, address lists, hashes of machine tokens, session key ids, session length, `not_before`.
- The router checks locally: a valid signed session cookie, a machine token (`Authorization: Bearer`, compared in constant time against the hashes), or an allowed address passes. Otherwise a browser page load is sent to `/.kild/access/login?rd=`, everything else gets 401 with what is needed. The session cookie carries subject, method, policy hash and expiry and is verified without asking the core, the way Cloudflare Access applications validate its signed token [cf-access].
- Revocation: every policy change, membership change or "sign everyone out" raises the route's `not_before`; a cookie issued before it goes back through the core once, silently, and is renewed only if the central session still qualifies.
- Sign-in runs in the core. Password: stored as a sealed secret, checked in constant time, attempts limited per address and service with the gate's limiter, and challenged when Cap is linked. Emailed code: single use, ten minutes, five attempts, stored hashed, needs SMTP; the answer is the same whether the address is allowed or not. Kild account and single sign-on: the central session on the instance's own host, handed to the service's host with a one-time code (30 s, single use, bound to the host). Tailscale identity: only on routes of an `n/ts` exposure, from the headers its origin front vouches for (D140).
- Identity for the app: `X-Kild-User`, `X-Kild-Email` and a signed `X-Kild-Identity` (a short-lived token, keys at `/.well-known/kild/jwks.json`). The same headers arriving from the client are always removed.
- Share links: a record (`share.link`) with a random host under the automatic domain, expiry, use limit, optional password or policy. `core/router/edge` adds the host to the resource's route, or makes a route for a service with no public domain. Expiry is enforced twice: a job at the expiry time removes the route, and `access_json` carries the expiry so the router refuses on its own if the core is down. A use is counted when a visitor is first given a pass cookie, so the limit counts visitors, not requests. A TCP port gets a temporary public port with an optional address list.

**API and data.** `access` in service config (staged). `POST /v1/resources/{id}/shares`, `GET /v1/environments/{id}/shares`, `POST /v1/shares/{id}/extend`, `DELETE /v1/shares/{id}`, `POST /v1/services/{id}/access/sign-out-all`. Permissions `service.access.write`, `service.share`. Audit: every sign-in, failure burst, link creation, extension and revocation.

**Settings.** `access.session.max_age` 24 h; `access.clock_leeway` 60 s; `access.code.lifetime` 10 min; `access.code.attempts` 5; `access.code.resend_interval` 60 s; `access.password.attempts` 10 per 10 min; `access.handoff.lifetime` 30 s; `share.enabled` on; `share.default_lifetime` 1 h; `share.max_lifetime` 7 d; `share.max_per_environment` 50.

**Edge cases.**
1. `rd` pointing off the host: replaced by `/`. Pins `TestLoginRedirectSafe`.
2. The policy is removed: old cookies mean nothing and the service is public. Pins `TestPolicyRemoved`.
3. A user is removed from the project: their session ends at the next request. Pins `TestMembershipChangeRevokes`.
4. A bypass pattern and `/webhooks/../admin` or encoded slashes: matched on the path as the router normalises it. Pins `TestBypassNormalised`.
5. A WebSocket upgrade or a fetch with an expired session: 401, no redirect. Pins `TestExpiredSessionNoRedirectForPrograms`.
6. Five wrong codes: the code is void; resend is limited. Pins `TestEmailCodeAttempts`.
7. Emailed code with no SMTP configured: refused at stage, naming the setting. Pins `TestEmailNeedsSMTP`.
8. The core is down: valid sessions keep working, a new sign-in gets the router's "sign-in is unavailable" page with a retry, never the app. Pins `TestAccessFailsClosed`.
9. The clocks of router and core differ by less than the leeway: accepted; by more: refused with a message that names the clock. Pins `TestClockLeeway`.
10. A link expires while the core restarts: the router refuses by the expiry in its own config. Pins `TestShareExpiresWithoutCore`.
11. A generated share host already exists: a new one is drawn; every web host still belongs to one service (D153). Pins `TestShareHostUnique`.
12. Extend and revoke at the same moment: one wins, by record version. Pins `TestShareRace`.
13. A share link to a sleeping service: it wakes through the activator. Pins `TestShareWakes`.
14. A PR environment copies the policy and no share link. Pins `TestPreviewCopiesPolicyOnly`.
15. A client sends `X-Kild-User` itself: removed before the app sees it. Pins `TestIdentityHeadersStripped`.
16. A machine token is listed by name and last use; only its hash is stored. Pins `TestMachineTokenHashed`.
17. The use limit with two visitors arriving together on the last use: one gets in. Pins `TestShareUseLimitRace`.
18. A document from before: no `access`, public. Pins `TestNoPolicyIsPublic`.
19. The handoff code used twice or on another host: refused. Pins `TestHandoffSingleUse`.
20. The enumeration check: an unknown email and a known one get the same answer and timing class. Pins `TestEmailCodeNoEnumeration`.

**Cite in commits.** [cf-access] [oauth2-proxy] [vercel] and D140, D153.

**Exit checks.** Conformance scenarios for the access check on `n/caddy`, the template routers and the fake; a parity test signs in with each method against fakes and opens a share link that then expires.

#### `analytics`: analytics from the router, with counting filters (D202, D38)

**Scope.** Per web service, from the HTTP logs, no script: requests, estimated visitors, top paths, referrers, status codes, latency percentiles, countries; bots separated by the counting filters of D38 with presets, a test box, a preview and Recount; hourly rollups kept 13 months. Builds `core/projdb`.

**Owns.** New `core/projdb/`, `core/analytics/`, new `core/api/ops_analytics*.go`, `web/src/analytics/`, `referer` on the access line in `plugins/ingress/caddy/logwriter.go` and `plugins/ingress/internal/tmpl/logs.go` (additive). One-line seam in `core/telemetry/pipeline.go`.

**Design.** An Analytics tab: four stat tiles (visitors, requests, median and p95 latency, error share) with fixed sizes, a range picker, one area chart with bots as a separate toggled series, and tables for paths, referrers, countries and status codes. Filtered traffic is its own figure with a breakdown by preset. The filters editor has the two lists, one-click presets, the test box and the "would have filtered 12% of the last 7 days" preview; Recount asks first and shows progress. The tables' context menus carry Exclude this user agent, Exclude this address, Exclude this /24, Always count (spec). Read the `dataviz` skill before the charts. References: Plausible [plausible], Vercel Web Analytics [vercel], Cloudflare Web Analytics, GoAccess.

**Engineering.**
- Ingest hangs off the place access lines are already counted (`core/telemetry/requests.go`), through a bounded channel that drops the oldest and counts drops: analytics never slows logging or the router.
- A visitor is `hash(daily salt + service + address + user agent)` fed to a HyperLogLog sketch per service and hour [plausible][hll]. The salt is random, replaced at UTC midnight and the old one deleted, so nothing links two days. Raw addresses never reach a rollup. Ranges over several days add daily estimates, as Plausible does.
- Rollups are rows in `analytics.db` (per project, `core/projdb`): one row per service and hour (counts, a latency histogram, the sketch) and one per service, hour, dimension and key, at most `analytics.rollup.max_keys` keys per dimension with the rest under "(other)". The current hour is written whole every flush, so a flush is idempotent and a crash loses at most one interval; on start the stored hour is loaded and merged.
- One endpoint returns every panel of the page in at most six queries.
- Filters are compiled once per config revision, Aho-Corasick for substrings and a prefix structure for ranges (spec, D38), and run only in this pipeline. A benchmark holds matching under 5 microseconds a request with every preset on.
- Recount is a resumable job over the raw logs still kept, one hour at a time, one per service; it rewrites only hours before the current one.
- `core/projdb`: `Open(project, name)`, WAL, one writer goroutine per file, a migration list per name, a bounded cache of open files, `VACUUM INTO` for backups, a size quota, quarantine of a corrupt file (renamed, a fresh one made, an alert).

**API and data.** `analytics` in service config: `{count, exclude[], alwaysCount[], presets[{id, version}]}`. `GET /v1/services/{id}/analytics`, `GET /v1/analytics/presets`, `POST /v1/services/{id}/analytics/test`, `POST .../preview`, `POST .../recount`. No system migration.

**Settings.** `analytics.enabled` on; `analytics.retention` 396 d; `analytics.flush.interval` 60 s; `analytics.ingest.buffer` 10000; `analytics.rollup.max_keys` 500; `analytics.filters.max_rules` 200; `analytics.filters.default_presets` (spec's defaults); `analytics.path.strip_query` on; `analytics.referrer.full` off; `analytics.preview.max_lines` 200000; `projdb.open.max` 64; `projdb.file.max_bytes` 2 GiB.

**Edge cases.**
1. A restart in the middle of an hour: counts continue from the stored hour, nothing is counted twice. Pins `TestRestartMidHour`.
2. Midnight with requests in flight: each is hashed with the salt of its own day. Pins `TestSaltRotation`.
3. An attacker requests a million distinct paths: the dimension is capped, the rest is "(other)", memory is bounded. Pins `TestCardinalityCap`.
4. A user agent or referrer of 10 KiB: truncated to 256 bytes. Pins `TestFieldTruncation`.
5. The disk is full at a flush: kept in memory for a bounded number of intervals, then the oldest is dropped with an alert. Pins `TestFlushDiskFull`.
6. The file is corrupt: quarantined, the pipeline carries on. Pins `TestCorruptFileQuarantined`.
7. Recount while live traffic arrives: only past hours are rewritten. Pins `TestRecountLeavesCurrentHour`.
8. A recount is interrupted: it resumes at its cursor. Pins `TestRecountResumes`.
9. A late line for an hour already flushed: merged into that hour. Pins `TestLateLine`.
10. A regular expression rule with nested repetition: RE2 keeps it linear; rules over the cap are refused. Pins `TestFilterLimits`.
11. A preset changes with a release: the service keeps its version and shows "preset updated" with a diff. Pins `TestPresetVersion`.
12. A malformed or zoned address: the request counts, the visitor hash is skipped. Pins `TestBadAddress`.
13. `only-allowlisted` with an empty list: nothing counts and the page says why. Pins `TestEmptyAllowlist`.
14. Always count beats exclude. Pins `TestAllowBeatsExclude`.
15. A service is deleted: its rows go; a project is deleted: its file goes. Pins `TestDeleteRemovesRows`.
16. No GeoIP file: the countries panel shows how to turn it on. Pins `TestNoGeoIP`.
17. Retention: hours older than the setting are pruned in batches. Pins `TestRetentionPrune`.
18. The ingest buffer overflows under a burst: drops are counted and shown, the router is unaffected. Pins `TestIngestDrops`.
19. Two flushes requested at once: one writer, in order. Pins `TestSingleWriter`.
20. An upgrade with no analytics config: the default presets apply. Pins `TestDefaultPresets`.

**Cite in commits.** [plausible] [hll] [vercel] and D38, D155.

**Exit checks.** A parity test feeds access lines through the pipeline and reads the page endpoint; `projdb` has its own test suite (open, migrate, quota, quarantine, backup) that `queues`, `kv` and `inspector` reuse.

#### `toolcache`: remote caches for build tools (D206)

**Scope.** `bc` gains blob calls; a cache gateway in the core; adapters for Turborepo, Nx, Bazel (HTTP), Gradle, Maven, ccache, sccache and Go; injection into builds; `kild cache env` and `kild cacheprog`; the poisoning rule; per-tool figures on the cache screen. Not in this package: pull-through proxies for package registries.

**Owns.** `proto/kild/buildcache/` (additive), blob files in `plugins/buildcache/{local,s3,fake}/`, new `core/toolcache/`, new `core/api/ops_toolcache*.go`, new files in `web/src/cache/`, `cmd/kild` `cache env` and `cacheprog`. Seam in `core/build` (token and injection).

**Design.** The cache screen gains a Tool caches section: one row per tool with a switch, size, hit ratio and last use, and Clear and Copy settings in its context menu. "Use outside Kild" opens a small sheet with the `kild cache env` output for the chosen tool. Time saved is shown only where the tool reports it. References: Turborepo's remote caching [turbo], Nx's self-hosted cache [nx-cache], Depot's and BuildBuddy's cache screens.

**Engineering.**
- `BlobStat`, `BlobGet` (stream), `BlobPut` (stream, with size and SHA-256, written to a temporary name and renamed), `BlobDelete`. `bc/local` and `bc/s3` implement them; `bc/none` and `bc/registry` declare `tool_caches` false and the screen says so.
- The gateway mounts each adapter under `/v1/cache/<tool>/`: Turborepo's artifact calls and its status and events [turbo], Nx [nx-cache], Bazel's `/ac/` and `/cas/` with the CAS key checked against the body's hash [bazel-http], Gradle and Maven's key paths [gradle-cache], ccache's HTTP storage [ccache-http], sccache through the S3 gateway on an internal bucket [sccache]. Go uses `kild cacheprog`, a helper that speaks `GOCACHEPROG`'s JSON protocol (get, put, close) with a local directory in front of the gateway [cacheprog][go124].
- Scopes implement the poisoning rule: builds of protected branches write the shared scope; PR builds read it and write their own; fork builds get no token. The token is short-lived, signed, carries its scopes and is checked without a store read.
- Injection: the builder detects the tool and passes the endpoint and token as build secrets and tool settings (for Bazel with a local fallback, so a cache error never fails a build).
- Limits: blob size, a quota per project that follows the build cache's, pruning by last use, a rate limit per token.

**API and data.** `GET /v1/projects/{id}/tool-caches` (per tool: size, hits, misses), `PUT .../{tool}` (on or off), `DELETE .../{tool}` (clear), `POST /v1/cache/token`. Metrics `kild_toolcache_requests{tool,result}` and `kild_toolcache_bytes{tool}`.

**Settings.** `toolcache.enabled` on; `toolcache.blob.max_bytes` 2 GiB; `toolcache.token.lifetime` build timeout plus 10 min; `toolcache.rate` 200 per second per token; `toolcache.<tool>.enabled` on, per project.

**Edge cases.**
1. An upload is cut: no partial blob is ever readable. Pins `TestBlobPutAtomic`.
2. Two writers of one key: both succeed and the blob is whole. Pins `TestBlobPutConcurrent`.
3. A Bazel CAS body that does not match its key: 400. Pins `TestCASDigestCheck`.
4. A key containing `../` or anything outside the allowed characters: 400. Pins `TestKeyValidation`.
5. A fork build: nothing is injected. Pins `TestForkGetsNoCache`.
6. A PR build writes to the shared scope: 403. Pins `TestPRScopeWrite`.
7. The token expires during a build: 401, and every injected tool carries on without the cache. Pins `TestExpiredTokenIsAMiss` (per adapter).
8. The quota is full: the put is refused with the status the tool treats as a miss, and the screen names the quota. Pins `TestQuotaFull`.
9. A get while pruning: the blob is served whole or missing, never cut. Pins `TestGetDuringPrune`.
10. A backend without the capability: the section is unavailable with the reason. Pins `TestCapabilityFalse`.
11. A blob over the size limit: refused before the body is read. Pins `TestBlobTooLarge`.
12. `cacheprog`: stdin closes during a put, requests overlap, the disk path is absolute on Windows, the gateway is unreachable (local only). Pins `TestCacheprogProtocol`.
13. Turborepo's signed artifacts: the tag header is stored and returned. Pins `TestTurboArtifactTag`.
14. HEAD and conditional requests where the protocol uses them. Pins `TestAdapterHead`.
15. A `bc` component built before the calls existed: capability false, nothing breaks. Pins `TestOldBuildcacheComponent`.
16. Clock skew at token expiry: the leeway setting. Pins `TestTokenLeeway`.

**Cite in commits.** [turbo] [nx-cache] [bazel-http] [gradle-cache] [ccache-http] [sccache] [cacheprog] [go124].

**Exit checks.** The `buildcache` conformance suite gains blob scenarios; each adapter has a test driven by a recorded exchange of its tool; a parity test builds twice and sees hits.

### Wave 3

#### `dns`: DNS providers (`dns/*`, D201)

**Scope.** The `dns` kind with `dns/cloudflare`, `dns/route53`, `dns/hetzner`, `dns/digitalocean`, `dns/rfc2136` and a fake; records made and verified when a custom domain is added; wildcard certificates through DNS challenges; automatic domains under the owner's own zone; ownership markers; drift reports.

**Owns.** `proto/kild/dns/`, `plugins/dns/`, new `core/dns/`, new `core/api/ops_dns*.go`, `web/src/dns/`, the DNS challenge wiring in `plugins/ingress/caddy/` (new file). Seam in the domain flow (`core/api` domains) and `core/component` (the kind).

**Design.** Settings, Domains and DNS: connect a provider with the generated form, a line saying which token permissions are enough, and Test (lists the zones). Adding a custom domain whose zone is connected shows "Create the records for me", on by default, with the exact records before anything is written, then three live steps (record created, visible, certificate issued). Copy and paste stays as the fallback. A drifted record shows a warning on the domain row with Repair. References: Vercel's and Netlify's domain setup, Cloudflare's custom domains for Pages, external-dns' ownership records [external-dns].

**Engineering.**
- Contract: `GetCapabilities` (record types, apex alias, proxied flag, minimum TTL), `Validate`, `ListZones`, `ListRecords`, `UpsertRecords`, `DeleteRecords`. The components wrap libdns providers, whose small interfaces (get, append, set, delete, list zones) map onto it directly [libdns]; `rfc2136` speaks dynamic update with TSIG [rfc2136].
- Ownership: beside every name Kild manages it writes a TXT record at `_kild.<name>` holding the instance and resource ids, the registry pattern external-dns uses [external-dns]. Kild changes or deletes a record only when its marker is there and names this instance.
- A reconciler computes the wanted records from the domains in each head revision and diffs per zone: on every apply and every `dns.reconcile.interval`, as a job with `UniqueKey dns:<zone>`, batched into as few provider calls as the API allows, idempotent, retried with backoff. A record at a wanted name without a marker is a conflict and is never overwritten.
- Subdomains get a CNAME to the service's generated domain; an apex gets the provider's alias type when it has one, else A and AAAA records to the instance's public addresses.
- Wildcard certificates: `TlsPolicy` carries the DNS challenge (provider and its sealed config, the way an uploaded key already travels), and `n/caddy` solves DNS-01 through the same provider code, removing its TXT record afterwards even when issuance fails [lets-dns01].
- Removing a domain, service or environment removes its records and markers; if the provider cannot be reached the removal stays as a retried tombstone that the page lists.

**API and data.** `GET /v1/dns/zones`, `GET /v1/dns/records?domain=`, `POST /v1/domains/{id}/dns/{plan|apply|repair}`, `GET /v1/dns/drift`. Records `dns.managed` (what Kild made) and `dns.orphan` (tombstones). `domains.auto.zone` for own-zone automatic domains.

**Settings.** `dns.reconcile.interval` 15 min; `dns.drift` report; `dns.record.ttl` 300 s; `dns.propagation.timeout` 10 min; `dns.batch.max` 100; `dns.cloudflare.proxied` off.

**Edge cases.**
1. No connected zone matches the domain: the copy and paste flow, with no error. Pins `TestNoZoneFallsBack`.
2. Two providers hold a matching zone: the longest suffix wins; a tie asks. Pins `TestZoneMatch`.
3. A record exists that Kild did not make: a conflict that names the record and both fixes. Pins `TestUnmanagedRecordConflict`.
4. The marker exists and the record was deleted by hand: recreated, reported as drift. Pins `TestDriftRecreate`.
5. The provider is down while a domain is added: the domain waits and retries; adding it does not fail. Pins `TestProviderDownOnAdd`.
6. A batch half succeeds: the next pass converges. Pins `TestPartialBatchConverges`.
7. A domain is removed during a reconcile: the removal wins. Pins `TestRemoveDuringReconcile`.
8. The provider is unreachable on delete: a tombstone, retried, visible. Pins `TestDeleteTombstone`.
9. A TTL below the provider's minimum: raised to it, with a note. Pins `TestTTLClamp`.
10. A proxied Cloudflare record: off by default so HTTP challenges work; turning it on warns. Pins `TestProxiedDefault`.
11. A CAA record that forbids the certificate authority: detected and explained. Pins `TestCAADetected`.
12. An apex with no alias type and no public address known: an error with the setting to set. Pins `TestApexNeedsAddress`.
13. Internationalised names, upper case, a trailing dot: normalised once. Pins `TestNameNormalisation`.
14. A wildcard and an explicit subdomain together: both kept. Pins `TestWildcardAndExplicit`.
15. The challenge TXT record after a failed issuance: removed. Pins `TestChallengeCleanup`.
16. The provider answers 429: backoff, no duplicate records. Pins `TestProviderRateLimit`.
17. A token without the needed permission: the message names the permission. Pins `TestTokenPermission`.
18. The instance is restored onto a host with new addresses: the A records it owns are updated. Pins `TestAddressChange`.
19. Two Kild instances share a zone: neither touches the other's records. Pins `TestInstanceIsolation`.
20. TSIG with a skewed clock: the error names the clock. Pins `TestTSIGClock`.

**Cite in commits.** [libdns] [external-dns] [rfc2136] [lets-dns01].

**Exit checks.** A `dns` conformance suite that the fake and every provider (against recorded exchanges) pass; a parity test adds a domain with the fake provider and sees it become ready.

#### `queues`: queue resources (`q/*`, D207)

**Scope.** The `q` kind with `q/builtin` and `q/redis` (Q5) and a fake; the `queue` resource on the canvas; `core/dataapi` with resource tokens; publish, pull, acknowledge, push delivery; delay, retries with backoff, dead letters, visibility timeout, ordering key, deduplication id, batches, consumer concurrency and rate limits; the dashboard; TypeScript, Python and Go clients; function queue triggers on queue resources.

**Owns.** `proto/kild/queue/`, `plugins/queue/`, new `core/dataapi/`, `core/queues/`, new `core/api/ops_queues*.go`, `web/src/queues/`, `sdk/` clients (generated). Seams in `core/domain` (the kind), `core/functions/triggers.go`, the canvas catalog and edge injection.

**Design.** A Queue card with a depth sparkline, the age of the oldest message and its consumers. Drawing an edge to a service or function injects the endpoint and a scoped token. The panel has Messages (browse and peek without consuming, requeue, purge after typing the name), Metrics (depth, age, in and out rates, dead letters), Consumers and Settings. The context menu: Send a test message, Peek, Requeue dead letters, Purge. References: the SQS console, Cloudflare Queues, Upstash QStash, RabbitMQ's management screen.

**Engineering.**
- Contract: create, delete, stats, publish (batch), pull (max, visibility, wait), ack, nack (delay), extend, peek, purge, requeue. Capabilities say what a store lacks.
- `q/builtin` keeps one `projdb` file per queue. A message row has state, `visible_at`, attempts, group key, deduplication id and a receipt drawn per delivery. The claim is one `UPDATE ... RETURNING`, the shape `core/queue` already uses and tests. Delivery is at least once with a visibility timeout and a dead-letter state after the last attempt [sqs-vt]. With an ordering key the next message of a group stays hidden while one is in flight, and a deduplication id within the window returns the first message's id [sqs-fifo]. Publishes are grouped into one transaction by the single writer and synced before they are acknowledged (`queue.builtin.sync`).
- Push delivery is a dispatcher in the core per queue: it posts to a service or a function's queue handler inside the environment, by resource id, never to a free URL; a 2xx acknowledges, anything else is a nack with backoff; concurrency and rate are per consumer.
- `core/dataapi`: `/v1/data/queues/{id}/...`. A resource token names one resource, its verbs and a generation; it is signed with the environment's key and checked against an in-memory view of the head revision, so no request reads the system database. Rotating the generation revokes every token of the resource. Bodies, batches and waiters are capped; over the rate the answer is 429 with `Retry-After`, which is the back-pressure.
- `q/redis`: streams with consumer groups for delivery and claims of idle entries for the visibility timeout, a sorted set for delays [redis-streams]; it declares no ordering key.
- Functions: a function connected to a queue resource is triggered from it; the table-backed queue stays for Kild's own work and for existing functions, with a "Move to a queue resource" action.
- Metrics every 15 s per queue from a counters table kept in the same transactions, so depth is never a table scan.

**API and data.** Resource kind `queue` with config `{store, visibility, maxAttempts, retry{base,max}, delay, dedupWindow, maxBytes, push[{target, concurrency, rate}]}`. Data API: `POST messages`, `POST pull`, `POST ack`, `POST nack`, `POST extend`; dashboard routes for peek, requeue, purge under `/v1/queues/{id}/`. No system migration.

**Settings.** The existing `queue.*` defaults apply to resources too; new: `queue.builtin.sync` full; `queue.pull.max_wait` 20 s; `queue.pull.max_waiters` 1000; `queue.dedup.window` 5 min; `queue.file.max_bytes` 2 GiB; `dataapi.rate` 500 per second per token; `dataapi.body.max_bytes` 1 MiB.

**Edge cases.**
1. A consumer dies after its work and before its ack: the message comes again. Pins `TestRedeliveryAfterTimeout`.
2. An ack with a receipt from before a redelivery: 409, the message stays with the new consumer. Pins `TestStaleReceipt`.
3. Extend on an expired receipt: 409. Pins `TestExtendExpired`.
4. A message that always fails: dead after the last attempt, with its last error. Pins `TestDeadLetter`.
5. One message of a batch is too large: the whole batch is refused and the index named. Pins `TestBatchAtomic`.
6. The same deduplication id inside and after the window. Pins `TestDedupWindow`.
7. A dead message at the head of an ordered group: the group continues. Pins `TestOrderedGroupAfterDead`.
8. The clock jumps forward or back: a message may come early or late, none is lost. Pins `TestClockJumpNoLoss`.
9. A restart with messages in flight: they become visible after their timeout. Pins `TestRestartInFlight`.
10. The file reaches its quota or the disk is full: publish is refused with 507 and the fix, acks still work. Pins `TestQueueFull`.
11. Purge while consumers hold receipts: their acks do nothing. Pins `TestPurgeWithReceipts`.
12. Deleting a queue that holds messages: asks with the count; the file goes after the undo window. Pins `TestDeleteWithMessages`.
13. A long poll whose client leaves: cancelled. More waiters than the cap: 429. Pins `TestLongPoll`.
14. The push target is asleep: it is woken and the wait is not an attempt. The target was deleted: the queue pauses and says so. Pins `TestPushTargetStates`.
15. A token for another resource: 403. A token from before a rotation: 401. Pins `TestResourceToken`.
16. Ten million messages: peek pages by id, stats are constant time. Pins `TestStatsCounters`.
17. A binary body. Pins `TestBinaryBody`.
18. A PR environment gets an empty queue; a backup and restore brings in-flight messages back as visible. Pins `TestPreviewEmpty`, `TestBackupRestore`.
19. The Redis store is unreachable: 503 with the fix, the resource shows the error. Pins `TestRedisDown`.
20. Functions on the table-backed queue from before: unchanged. Pins `TestOldFunctionQueues`.

**Cite in commits.** [sqs-vt] [sqs-fifo] [redis-streams] [jetstream] and `core/queue`'s own sources.

**Exit checks.** A `queue` conformance suite passed by the fake, `q/builtin` and `q/redis` (against miniredis or a fake); a parity test publishes from one service, receives by push in another and by trigger in a function.

#### `rotation`: secret rotation (D205)

**Scope.** Rotators `random`, `database` (Postgres, MySQL, MariaDB first) and `hook`; a schedule per secret or "rotate now"; dependents redeployed in dependency order; the old value valid until the new one is confirmed; age warnings for secrets that cannot rotate.

**Owns.** New `core/rotation/`, new `core/api/ops_rotation*.go`, `web/src/rotation/`, rotator SQL as new files in `core/dbx/`. Seams in the variables table UI and `core/vars` (metadata).

**Design.** A secret shows its age; the context menu has Rotate now, Set schedule and Rotation history. The Rotate dialog lists what will happen and what will redeploy (the same impact list an apply shows) and asks first. Progress is a stepper: create, switch, redeploy, verify, retire the old one. A secret that cannot rotate gets an age warning past the threshold. For `random` the dialog says plainly that anything signed with the old value stops working. References: AWS Secrets Manager's rotation [aws-rot][aws-alt], Vault's database secrets [vault-db], Doppler's rotated secrets.

**Engineering.**
- A run is a record (`secret.rotation`) and a job per step, after AWS's four steps [aws-rot]: create (the new value, sealed, pending), set (make it real at the target), test (connect with it), finish. Kild adds switch (a system changeset that sets the variable, then redeploys dependents in dependency order through the deploy engine) and verify (dependents healthy) between test and finish. Every step can run twice.
- A failure before switch discards the pending value and changes nothing. A failure after switch puts the old value back, which still works, redeploys, and alerts. Finish waits `rotation.grace` and until no active deployment still uses the old value, then drops the old credential and wipes the pending value from the record.
- `database`: alternating users [aws-alt]. Postgres: a second login role that is a member of the first and takes its role on login, so ownership and privileges do not change. MySQL 8: the dual password (`RETAIN CURRENT PASSWORD`). MariaDB: a second user with the grants copied. The administrator's own password rotates as a single user with a short window and a warning. Other engines get the age warning.
- `hook`: a function in the environment or a webhook with a signed body and an idempotency key per step; a webhook goes through the outbound guard `core/webhooks` already has (no loopback, link-local or metadata addresses, the address fixed at connect time).
- Schedules sit in the variable's metadata in the environment document; the scheduler asks `Gates.MayStart` (freeze windows, approvals) and holds one rotation per variable and per database at a time.
- New values are never logged and never leave the record unsealed; every step is audited; permission `secret.rotate`.

**API and data.** `POST /v1/environments/{id}/variables/{name}/rotate`, `GET .../rotations`, `PUT .../rotation` (rotator and schedule, staged), `POST /v1/rotations/{id}/cancel`. Live topic `rotation.<id>`. Records only.

**Settings.** `rotation.grace` 1 h; `rotation.grace.max_wait` 7 d; `rotation.verify.timeout` 10 min; `rotation.hook.timeout` 30 s; `rotation.hook.attempts` 3; `secrets.age.warn` 180 d; `rotation.password.length` 32; `rotation.password.alphabet` (letters and digits, safe inside a URL).

**Edge cases.**
1. A crash between set and switch: the run resumes and set runs again harmlessly. Pins `TestResumeAfterSet`.
2. The database is unreachable at create: the run fails and nothing changed. Pins `TestFailBeforeSwitch`.
3. A dependent is unhealthy after the switch: the old value returns and the run ends failed. Pins `TestRollbackOnUnhealthy`.
4. The grace period ends while a paused deployment still uses the old value: finish waits, then warns at the maximum. Pins `TestFinishWaitsForOldUsers`.
5. Two rotations of one database: serialised. Pins `TestOnePerDatabase`.
6. A rotation requested during a deploy or a canary: it waits. Pins `TestWaitsForDeploy`.
7. Someone edits the variable during a run: the run stops with a conflict and discards its pending value. Pins `TestManualEditConflict`.
8. Other services reference the secret: all of them are dependents. Pins `TestDependentsFromReferences`.
9. The hook answers 500, times out, or returns an empty value: retried, then aborted before switch. Pins `TestHookFailures`.
10. The hook URL resolves to a local address: refused. Pins `TestHookSSRF`.
11. A role name that already exists: reused if it is Kild's, otherwise a clear conflict. Pins `TestRoleCollision`.
12. A pooler in front of the database: reloaded with the new credential. Pins `TestPoolerReload`.
13. MySQL below the dual-password version and MariaDB: the copied-grants path. Pins `TestEngineStrategy`.
14. A schedule fires in a freeze window: deferred and announced. Pins `TestScheduleInFreeze`.
15. A PR environment's cloned database: rotated on its own, the base is untouched. Pins `TestPerEnvironment`.
16. A secret with no metadata from before: its age is the last revision that changed it. Pins `TestAgeFromRevisions`.
17. The pending value after finish, cancel or failure: gone from the record. Pins `TestPendingWiped`.
18. A generated password inside `DATABASE_URL`: no character needs escaping. Pins `TestPasswordURLSafe`.

**Cite in commits.** [aws-rot] [aws-alt] [vault-db].

**Exit checks.** A parity test rotates a Postgres template's password against a fake engine seam and sees dependents redeploy in order; a second forces the rollback path.

### Wave 4

#### `kv`: key-value resources (`kv/*`, D207)

**Scope.** The `kv` kind with `kv/builtin` and `kv/redis` and a fake; the `kv` resource; get, put, delete, list by prefix, bulk, compare-and-set, counters, watch; expiry per key, namespaces, a value size limit; browse, edit, import and export; clients.

**Owns.** `proto/kild/kv/`, `plugins/kv/`, new `core/kvs/`, new `core/api/ops_kv*.go`, `web/src/kv/`, its routes in `core/dataapi`.

**Design.** A Key-value card; the panel is a virtualised table with a prefix filter and a namespace picker, an inline editor that shows JSON as JSON, an expiry column that counts down, and import and export. Context menu: Copy key, Copy value, Edit, Set expiry, Delete. Reuse the parts of `web/src/data/RedisBrowser.tsx`. References: Cloudflare's KV dashboard [cf-kv], Upstash's data browser, Deno KV.

**Engineering.**
- Contract: get, put (expiry, if-version, if-absent), delete (if-version), list (prefix, cursor, limit), bulk get and put (atomic), increment, watch. Capabilities: ordered list, watch, compare-and-set.
- `kv/builtin`: one `projdb` file per store, a table keyed by namespace and key with a value, a version and `expires_at`. Reads see earlier writes (one node). The version is a counter per store, returned as the entity tag and used for compare-and-set, the pattern etcd's transactions use [etcd-txn]. Expired keys are hidden on read and deleted by a sweeper in batches. A list is a range scan from the cursor, never a `LIKE`. Watch is a stream from the single writer with a bounded buffer and a "resync" signal when a reader is too slow or resumes too far back.
- Limits: key 512 bytes, value `kv.value.max_bytes`, list 1000, bulk 100, watchers per store; Cloudflare's published limits were the reference for the shape [cf-kv].
- `kv/redis`: plain commands with expiry, a script for compare-and-set; it declares no ordered list and no watch.

**API and data.** Resource kind `kv` with `{store, valueMaxBytes, defaultTtl}`. Data API: `GET|PUT|DELETE /v1/data/kv/{id}/keys/{key}` (`If-Match`, `If-None-Match: *`, `?ttl=`), `GET .../keys?prefix=&cursor=`, `POST .../bulk`, `POST .../incr/{key}`, `GET .../watch?prefix=&since=`. No system migration.

**Settings.** `kv.key.max_bytes` 512; `kv.value.max_bytes` 1 MiB; `kv.list.max` 1000; `kv.bulk.max` 100; `kv.watch.max` 100; `kv.watch.buffer` 1024; `kv.sweep.interval` 60 s; `kv.file.max_bytes` 2 GiB.

**Edge cases.**
1. Two writers compare-and-set one key: exactly one wins. Pins `TestCASRace`.
2. An expired key read before the sweeper ran: not found. Pins `TestExpiredHidden`.
3. A list while keys are written: unchanged keys appear once, none is skipped. Pins `TestListStableUnderWrites`.
4. A prefix containing `%` or `_`: literal. Pins `TestPrefixLiteral`.
5. Increment of a missing key, a non-number, and past the largest integer: starts at the delta, 409, 409. Pins `TestIncr`.
6. A slow watcher: dropped with the resync signal, the writer never waits. Pins `TestWatchSlowReader`.
7. Watch resuming from a version older than the buffer: 410. Pins `TestWatchTooOld`.
8. A value of zero bytes, and one a byte over the limit. Pins `TestValueSizes`.
9. An expiry of zero or below: 400. Pins `TestBadTTL`.
10. An import of a large file: streamed in batches, safe to run twice. Pins `TestImportIdempotent`.
11. An export during writes: one consistent snapshot. Pins `TestExportSnapshot`.
12. The quota is reached: 507 with the fix; deletes still work. Pins `TestKVFull`.
13. Deleting a namespace with a million keys: in batches, resumable. Pins `TestNamespaceDelete`.
14. A key that is not valid UTF-8 or is empty: 400. Pins `TestKeyValidation`.
15. A restart: watchers reconnect with `since` and miss nothing still in the buffer. Pins `TestWatchResume`.
16. The clock jumps: an expiry may come early or late by the jump, documented. Pins `TestTTLClockJump`.
17. A PR environment gets an empty store; backup and restore. Pins `TestPreviewEmpty`, `TestBackupRestore`.
18. Redis is unreachable: 503 with the fix. Pins `TestRedisDown`.

**Cite in commits.** [cf-kv] [etcd-txn].

**Exit checks.** A `kv` conformance suite passed by the fake, `kv/builtin` and `kv/redis`; a parity test writes from a service and reads from a function.

#### `static`: static sites (D208)

**Scope.** A `static` resource with no container: a repository with a build step and an output directory (detected for Vite, Astro and similar) or `kild up --static ./dist`; atomic deploys and instant rollback; single-page fallback, clean URLs, `_redirects`, `_headers`, long cache lifetimes for hashed assets, precompressed files, a custom 404; proxy rules to other services.

**Owns.** New `core/static/` (store, server, rules), new `cmd/kild` `static-serve` process and `up --static`, new `core/api/ops_static*.go`, `web/src/static/`. Seams in `core/domain` (the kind), `core/deploy` (a deployment that is a pointer), `core/registry/extract.go` (reuse).

**Design.** "Static site" in the Add picker, from a repository (the framework is detected and the build command and output directory are prefilled) or by dropping a folder. The card looks like a service with a Static badge and request numbers in place of CPU and memory. Deployments roll back at once and say so. Settings show the parsed `_redirects` and `_headers` with any bad line marked. References: Netlify's atomic deploys, `_redirects` and `_headers` [netlify-redirects][netlify-rewrites], Cloudflare Pages [cf-pages], Vercel, Render's static sites.

**Engineering.**
- Files are content-addressed: `<data>/static/blobs/<aa>/<sha256>`, shared by every deployment and site. A deployment is a manifest (path to hash, size, type, compressed variants), itself a blob. Going live is one atomic rename of the site's pointer file; rollback is the same rename.
- Build path: the normal builder builds the image, the output directory is copied out of it (`core/registry/extract.go`) and hashed. Upload path: the CLI sends the manifest, the server answers which hashes it lacks, the CLI sends only those, then commits; a commit checks every blob exists.
- Serving: `kild static-serve`, a small process of its own supervised like a router, so restarting or upgrading the server never takes sites down (the P1 rule). The router sends a site's hosts to it with `X-Kild-Site` set on the route, the way functions get `X-Kild-Function` (D126), so no router changes. It reads pointer files from disk and keeps a bounded cache of manifests.
- Lookup order, after Netlify [netlify-rewrites]: forced redirects, an exact file, clean URLs, `_redirects` rules (splats, placeholders, 200 rewrites), the single-page fallback (only for page navigations, so a missing asset is still a 404), then `404.html`. Hashed file names get a year and `immutable`; HTML is revalidated. Range, entity tags and conditional requests come from the standard library; a compressed variant has its own entity tag.
- Proxy rules ("/api/* to api") compile to managed `route` router rules, so there is no extra hop.
- Unreferenced blobs are swept by a job that never touches a blob younger than a day or a manifest among the last `static.deployments.keep`.
- Domains, access policies, analytics and error pages hang off the route and the resource id, so they work unchanged; each gets one test.

**API and data.** Resource kind `static` with `{source, build{command, output}, spa, cleanUrls, notFound, proxy[]}`. `POST /v1/static/{id}/deploys` (manifest), `PUT /v1/static/blobs/{hash}`, `POST /v1/static/{id}/deploys/{deploy}/commit`. No system migration.

**Settings.** `static.files.max` 20000; `static.file.max_bytes` 25 MiB; `static.site.max_bytes` 1 GiB; `static.redirects.max` 2000; `static.headers.max` 100; `static.deployments.keep` 20; `static.compress.min_bytes` 1024; `static.cache.assets` 1 year; `static.dotfiles` only `.well-known`; `static.manifests.cache` 256.

**Edge cases.**
1. A deploy while requests are served: each request sees one manifest from start to end. Pins `TestAtomicSwap`.
2. An upload is cut: nothing is committed and the blobs are swept later. Pins `TestUploadInterrupted`.
3. A blob is missing at commit: the commit fails and the live site is untouched. Pins `TestCommitVerifiesBlobs`.
4. The output directory is missing or empty: the deploy fails with the setting to change. Pins `TestEmptyOutput`.
5. `..`, a NUL, a backslash or a symlink in a path: refused or skipped with a warning. Pins `TestPathSafety`.
6. Windows separators from the CLI: normalised. Pins `TestWindowsPaths`.
7. `/about`, `/about/`, `/about.html` with clean URLs: one canonical address, no redirect loop. Pins `TestCleanURLs`.
8. A missing `/assets/app.123.js` on a single-page site: 404, not the index page. Pins `TestSPAFallbackOnlyForPages`.
9. A cycle in `_redirects`: reported at deploy. Pins `TestRedirectCycle`.
10. A 200 rewrite to an outside URL: refused; only services of the environment. Pins `TestRewriteInternalOnly`.
11. A bad line in `_redirects` or `_headers`: a warning with the line number, the rest applies. Pins `TestRuleParseErrors`.
12. A forbidden header in `_headers` (hop-by-hop, length): dropped with a warning. Pins `TestHeaderDenyList`.
13. A range request for a file with a compressed variant: the identity file is served. Pins `TestRangeIdentity`.
14. Conditional requests and HEAD. Pins `TestConditional`.
15. More files or bytes than the limits: refused before upload with the numbers. Pins `TestLimits`.
16. Two uploads of one hash at once. Pins `TestConcurrentBlobPut`.
17. Rollback to a deployment whose blobs are gone: not offered; the list shows kept deployments only. Pins `TestRollbackKeptOnly`.
18. The sweep during a deploy: young blobs are never swept. Pins `TestSweepGrace`.
19. The server process restarts: sites keep answering. Pins `TestServeSurvivesCoreRestart` (the serve process tested on its own).
20. A PR preview: a new manifest, no new blobs for unchanged files. Pins `TestPreviewSharesBlobs`.

**Cite in commits.** [netlify-redirects] [netlify-rewrites] [cf-pages] and D126.

**Exit checks.** A parity test uploads a folder, serves it through the fake router, deploys a second version and rolls back.

#### `chat`: chat operations (`chat/*`, D209)

**Scope.** The `chat` kind with `chat/discord`, `chat/slack` and a fake; the commands (status, deploy, rollback, a log excerpt, sleep and wake, approve and reject, ask the assistant), identical on every platform; linking a chat user to a Kild user; a channel subscribing to a project; every instance as a notification channel.

**Owns.** `proto/kild/chat/`, `plugins/chat/`, new `core/chatops/`, new `core/api/ops_chat*.go`, `web/src/chat/`. Seams in `core/notify` (a channel type), `core/gates` (approve), `core/assistant` (ask).

**Design.** Settings, Integrations, Chat: a guided setup per platform with copyable values (the interactions URL, the scopes needed) and Test. The link command (`/link` on Discord, `/kild-link` on Slack; every command has a name of its own since D398) answers privately with a one-time link; the confirmation page shows the chat user and asks, in the style of the device approval page (D180). A deployment is one message edited in place from started to its end, as the single pull request comment is. Buttons: Approve, Reject, Roll back, View logs. A dangerous command asks again with a button that expires. Log excerpts are private to the caller by default. References: Vercel's and GitHub's Slack apps, Slack's Block Kit and interactivity guides [slack-interactivity], Discord's interactions [discord-interactions], PagerDuty's acknowledge buttons.

**Engineering.**
- Contract: `Send`, `Update`, `Ingest` (the raw HTTP request of an interaction in, the immediate answer out), `Interactions` (a stream of neutral interactions), `Respond`, `LinkIdentity`. The core's public route `/v1/chat/{instance}/interactions` hands the untouched body to the component.
- The component verifies before it parses: Discord's Ed25519 signature over timestamp and body, 401 on failure, PING answered [discord-verify]; Slack's HMAC over `v0:timestamp:body` with a five-minute window [slack-verify]. It answers inside three seconds with a deferred acknowledgement and the core replies afterwards [discord-interactions][slack-interactivity].
- `core/chatops` owns the commands: it finds the linked Kild user (record `chat.identity`), checks `can()` as that user, runs the same API handler a person would call, and audits with that user as the actor. An unlinked user gets the link flow. A channel's subscription decides what is announced there, never what a user may do.
- Interaction ids are deduplicated, because platforms retry; approvals are compare-and-swap, so two presses give one approval.
- Sending respects each platform's limits with a queue per channel, backoff on 429 and collapsing of superseded updates.
- Bot tokens and signing secrets are sealed. Slack reply URLs are accepted only for Slack's own host. Log excerpts go through the existing scrubber and a length cap.

**API and data.** `GET/POST/DELETE /v1/chat/links` (identities), `GET/PUT /v1/projects/{id}/chat/subscriptions`, `POST /v1/chat/{instance}/interactions` (public, signed by the platform), `POST /v1/chat/link/confirm`. Records `chat.identity`, `chat.subscription`, `chat.message` (which message shows which deployment).

**Settings.** `chat.confirm.lifetime` 5 min; `chat.link.lifetime` 10 min; `chat.logs.private` on; `chat.logs.max_lines` 30; `chat.send.queue` 100; `chat.dedupe.window` 1 h; `chat.production.confirm` on.

**Edge cases.**
1. A bad signature, or a timestamp out of the window: 401, counted, nothing parsed. Pins `TestSignatureRejected`.
2. The same interaction delivered twice: one execution. Pins `TestInteractionDedupe`.
3. A command slower than three seconds: acknowledged at once, answered later. Pins `TestDeferredAnswer`.
4. The reply token expired before the answer was ready: an ordinary channel message instead. Pins `TestExpiredReplyToken`.
5. Two people press Approve: the first wins, the second is told who approved. Pins `TestApproveRace`.
6. A button on a message whose deployment is no longer waiting: "no longer waiting", nothing happens. Pins `TestStaleButton`.
7. The linked Kild user was disabled or lost the permission: refused with what, why and whom to ask. Pins `TestPermissionChecked`.
8. A chat user already linked tries to link a second Kild user: refused until unlinked. Pins `TestOneLinkPerChatUser`.
9. The bot was removed from the channel: the channel is marked broken and admins are told once. Pins `TestChannelBroken`.
10. A 429 from the platform: queued and retried; a flood collapses to the latest state. Pins `TestSendBackoff`.
11. A message over the platform's length limits: cut, with a link to the full view. Pins `TestMessageLimits`.
12. A restart with an interaction pending: answered "interrupted, run it again" or dropped if its token expired. Pins `TestPendingAfterRestart`.
13. The instance has no public URL: setup says so and how to fix it. Pins `TestNeedsPublicURL`.
14. Slack's URL verification and Discord's PING. Pins `TestHandshakes`.
15. A production rollback without the confirmation: nothing happens; the confirmation expires. Pins `TestProductionConfirm`.
16. A log excerpt containing a secret: scrubbed. Pins `TestLogScrub`.
17. A link confirmation opened by someone signed in as another user: it shows who asks and binds to the signed-in user only on confirm. Pins `TestLinkConfirm`.
18. The server clock is off by more than Slack's window: the error names the clock. Pins `TestClockSkewMessage`.

**Cite in commits.** [discord-verify] [discord-interactions] [slack-verify] [slack-interactivity] and D178 to D180.

**Exit checks.** A `chat` conformance suite passed by the fake; both platforms tested against recorded, correctly signed requests; a parity test approves a waiting deployment from the fake platform.

### Wave 5

#### `connect`: join an environment's network from a laptop (D211)

**Scope.** `kild connect <environment>` in two modes: ports (chosen services as local ports, no privileges) and tunnel (WireGuard, Linux and macOS; Windows later, Q4); `--as <service>` loads that service's variables; one peer per user and device with short-lived keys; a device list with revoke; off by default per environment.

**Owns.** New `core/connect/`, new `core/api/ops_connect*.go`, `cmd/kild` `connect` (in the slim CLI too), `web/src/connect/`, tunnel files in `plugins/network/bridge/` (new files) and the agent call for peers. Reuses `core/sshgw/forward.go` and `sdk/go/portfwd`.

**Design.** The command prints a small live table: each service, its local address, its state, and the line to copy; Ctrl-C disconnects and says so. `--as api` starts a shell with the variables, as `kild run` does. Environment settings, Connect: a switch and the device list (user, device, system, since, last seen, traffic) with Revoke in the row and its context menu. References: `fly proxy` and Fly's user-mode WireGuard [fly-proxy][fly-wg], `railway connect`, `pscale connect`, `kubectl port-forward`, Tailscale's device list [tailscale].

**Engineering.**
- Ports mode: `POST /v1/environments/{id}/connect/sessions` answers the SSH gateway's address and the forwards (service, internal name and port, a suggested local port). The CLI opens one SSH connection and listens on 127.0.0.1 only; each new local connection dials the service by its `.internal` name, so a redeploy is picked up without reconnecting. TCP only, and said so.
- Tunnel mode: the agent keeps one WireGuard interface per environment with nftables rules that let a peer reach that environment's network and nothing else. The private key is made on the laptop and never leaves it; the server stores the public key in a record (`connect.peer`) with an address from the environment's pool and an expiry; expired and revoked peers are removed by a sweeper and at agent start. The client needs root for the interface and sets split DNS for `.internal`; `kild connect --cleanup` undoes what a killed client left.
- Permission `environment.connect`; a protected environment needs an explicit grant; connect, disconnect and revoke are audited.

**API and data.** `POST /v1/environments/{id}/connect/sessions`, `POST .../connect/peers`, `GET .../connect/peers`, `DELETE /v1/connect/peers/{id}`. Environment config `connect: {enabled, modes}`. Records only.

**Settings.** `connect.enabled` on (the feature; each environment is still off); `connect.peer.ttl` 12 h; `connect.sweep.interval` 30 s; `connect.wireguard.port` 51820; `connect.pool.prefix` 24; `connect.local.bind` 127.0.0.1; `connect.reconnect.max_backoff` 30 s.

**Edge cases.**
1. A local port is taken: the next free one is used and printed. A port below 1024: moved up. Pins `TestLocalPortChoice`.
2. A service with no TCP port: listed as unavailable in ports mode. Pins `TestNoTCPPort`.
3. A redeploy while connected: new connections reach the new deployment. Pins `TestDialByNameEachTime`.
4. The environment is asleep: a message with `--wake`. Pins `TestSleepingEnvironment`.
5. The SSH gateway is off: the error names the setting. Pins `TestGatewayOff`.
6. The token expires during a session: renewed (D185) or a clean exit with the reason. Pins `TestTokenExpiry`.
7. The laptop sleeps and wakes: reconnect with backoff. Pins `TestReconnect`.
8. A peer is revoked while connected: dropped within one sweep, and the CLI says it was revoked. Pins `TestRevokeLive`.
9. The WireGuard port is in use, or the kernel has no WireGuard: the existing requirement text with its fix. Pins `TestTunnelRequirements`.
10. UDP is blocked: the handshake times out and the message suggests ports mode. Pins `TestHandshakeTimeout`.
11. The pool is exhausted: an error with the count and the setting. Pins `TestPoolExhausted`.
12. The laptop's own network overlaps the environment's: detected before any route is added. Pins `TestSubnetOverlap`.
13. Windows asks for tunnel mode: refused with the reason and ports mode offered. Pins `TestWindowsTunnel`.
14. `--as` with sealed variables: not revealed without the permission. Pins `TestAsRespectsSealed`.
15. The client is killed: the peer expires; `--cleanup` removes leftovers. Pins `TestCleanup`.
16. The agent restarts: peers are restored from the records. Pins `TestAgentRestartRestoresPeers`.
17. A forward to a public address: refused by the existing rule. Pins `TestForwardRule`.
18. Two devices of one user: two peers, each revocable. Pins `TestPeerPerDevice`.

**Cite in commits.** [fly-proxy] [fly-wg] [wireguard-go] [tailscale].

**Exit checks.** A test connects in ports mode through the in-process SSH gateway to a fake service; the tunnel's nftables and peer commands are checked against a fake dataplane, as the egress paths are.

#### `inspector`: inbound webhook inspector (D210)

**Scope.** Per service and path pattern: record incoming requests (headers and body up to a limit, secret headers masked), kept by time or count; replay to the same service, another environment, any target or a laptop; standalone capture URLs that forward with retries.

**Owns.** New `core/inspector/`, new `core/api/ops_inspector*.go`, `web/src/inspector/`, `cmd/kild` `inspector`. Seam in `core/router/edge` (managed rules).

**Design.** A Webhooks tab: the list on the left (method, path, status, time, size) with new rows springing in, the request and the service's answer on the right, and Replay, Copy as curl and Compare with the previous one. A replay of a request from a provider that signs a timestamp says it will be refused and why (a small table: Stripe and Slack five minutes, GitHub no timestamp). Capture URLs are created in one step and show their address and targets. References: webhook.site, Stripe's CLI and event replay [stripe-cli], Hookdeck [hookdeck], ngrok's inspector, GitHub's "Recent deliveries" [github-redeliver].

**Engineering.**
- Capture needs no router change: a capture rule becomes a managed `route` rule that sends matching paths to a recording reverse proxy in the core, which streams the request on to the service untouched and records beside it. If the proxy cannot be reached the router falls through to the service (a required behaviour, tested on each router).
- Recording never blocks: rows go through a bounded queue to `inspector.db` (`projdb`); when it is full the request is still proxied and the drop is counted. Bodies are kept up to `inspector.body.max_bytes` with their full length and hash; a cut body cannot be replayed and the button says so. Headers and bodies are sealed with the project's key; `Authorization`, `Cookie` and signature headers are masked for anyone without the reveal permission and used as they were for a replay (spec).
- Retention by count and by age, pruned on insert and daily.
- Replay is a job with an idempotency key: the original method, headers (hop-by-hop removed) and body, plus `X-Kild-Replay` with a hop count so a loop stops. A laptop replay is done by the CLI itself (`kild inspector replay <id> --to http://localhost:3000`), so it needs no tunnel.
- Capture URLs: a record and a random host; the answer is immediate and the forwards are jobs with retries. An outside target goes through the outbound guard `core/webhooks` has.

**API and data.** Service config `capture: [{path, keepCount, keepAge}]`. `GET /v1/services/{id}/captures`, `GET /v1/captures/{id}`, `POST /v1/captures/{id}/replay`, `POST/GET/DELETE /v1/environments/{id}/capture-urls`. Live topic `captures.<service>`.

**Settings.** `inspector.body.max_bytes` 256 KiB; `inspector.keep.count` 500; `inspector.keep.age` 7 d; `inspector.queue` 1000; `inspector.replay.max_hops` 3; `inspector.capture_urls.max` 20; `inspector.forward.attempts` 5.

**Edge cases.**
1. A body over the limit: proxied whole, stored cut, replay disabled with the reason. Pins `TestLargeBody`.
2. An upgrade (WebSocket) or a streamed body on a captured path: passed through, not recorded. Pins `TestStreamingPassThrough`.
3. A burst beyond the queue: every request is proxied, drops are counted. Pins `TestRecordingNeverBlocks`.
4. The recording proxy is down: the router sends the request to the service. Pins `TestFallThrough` (per router).
5. The service is down: the 502 is recorded. Pins `TestRecordsFailure`.
6. A viewer without the reveal permission: masked in the API, in curl and in exports. Pins `TestMasking`.
7. A replay that reaches a capture rule again: stops at the hop limit. Pins `TestReplayLoop`.
8. A replay to another environment without permission there: refused. Pins `TestReplayPermission`.
9. Replay pressed twice: one delivery. Pins `TestReplayIdempotent`.
10. A capture URL target that resolves to a local address: refused. Pins `TestForwardSSRF`.
11. A compressed request body: stored raw, shown decoded. Pins `TestEncodedBody`.
12. Pruning while the list is read: no missing pages. Pins `TestPruneWhileReading`.
13. The client leaves mid-body: recorded as incomplete. Pins `TestClientAbort`.
14. The project file is full or corrupt: recording stops with an alert, proxying continues. Pins `TestStoreFailure`.
15. A capture rule is removed: the managed rule goes with it. Pins `TestManagedRuleLifecycle`.
16. A PR environment copies capture rules and no recordings. Pins `TestPreviewCopiesRulesOnly`.

**Cite in commits.** [stripe-cli] [hookdeck] [github-redeliver].

**Exit checks.** A parity test records a request through the fake router, replays it and sees the same body and signature header arrive.

#### `insight`: right-sizing and the capacity planner (D214)

**Scope.** Suggestions per service from the last seven days (lower or raise memory and CPU limits, change replicas, enable scale-to-zero; an out-of-memory kill always suggests a raise), staged with one click, dismissible, never applied by themselves. Per node: capacity against limits, reservations and real use; "will it fit"; disk forecast for volumes, registry, build cache and telemetry.

**Owns.** New `core/insight/`, new `core/api/ops_insight*.go`, `web/src/insight/`.

**Design.** A small chip on a service card when there is a suggestion; a list per environment with one line each ("api: memory limit 1 GiB to 512 MiB, peak 310 MiB in 7 days"), a small chart, Stage change and Dismiss (7 days or for good), and the evidence on demand. A Capacity page for admins: per node, bars of capacity, limits, reservations and use for CPU, memory and disk; a "will it fit" box that takes a template or a service; forecast cards with days until full. Read the `dataviz` skill. References: the Vertical Pod Autoscaler's recommendations [vpa][k8s-vpa], AWS Compute Optimizer's evidence and risk, Kubecost, Grafana's linear prediction.

**Engineering.**
- Suggestions are computed by a daily job per environment and on demand, from a fixed number of queries grouped by service (never one per service), and cached in records. Memory follows the recommender's shape [vpa]: a high percentile and the peak over the window, a safety margin, rounding to a step, and a raise after an out-of-memory kill; a suggestion appears only when it differs from the limit by more than the hysteresis and the data covers enough of the window. CPU uses its p95. Fewer replicas only when every replica is idle; scale-to-zero only for web services with no requests for the idle period, never for databases.
- "Will it fit" is a pure function of the node's free capacity and a spec; the kill line counts, as the OOM threshold rule says.
- The disk forecast is a least-squares line over the last days of each usage series, fitted after the last large drop, on the filesystem as a whole with each category's share; under three days of data it says so.

**API and data.** `GET /v1/environments/{id}/suggestions`, `POST /v1/suggestions/{id}/{stage|dismiss}`, `GET /v1/capacity`, `POST /v1/capacity/fit`, `GET /v1/capacity/forecast`. Records `insight.suggestion`, `insight.dismissal`.

**Settings.** `insight.window` 7 d; `insight.coverage.min` 80%; `insight.memory.percentile` 99; `insight.memory.margin` 15%; `insight.memory.step` 128 MiB; `insight.memory.min` 32 MiB; `insight.hysteresis` 20%; `insight.oom.raise` 25%; `insight.cpu.percentile` 95; `insight.idle.days` 7; `insight.forecast.window` 14 d; `insight.forecast.min_days` 3.

**Edge cases.**
1. A service younger than the window or with gaps in its metrics: "not enough data". Pins `TestCoverage`.
2. No limit set: a limit is suggested and labelled as new. Pins `TestNoLimit`.
3. A job that spikes once a day: memory uses the peak, never the mean. Pins `TestSpikyWorkload`.
4. A runtime that sizes itself to the limit: flagged, lower confidence. Pins `TestSelfSizingRuntime`.
5. An out-of-memory kill after "dismiss for good": the raise shows anyway (spec). Pins `TestOOMOverridesDismiss`.
6. A raise above the project's quota: shown with the quota named. Pins `TestQuotaConflict`.
7. A staged suggestion and new data: the suggestion is recomputed, the staged change is left alone. Pins `TestStagedUntouched`.
8. A database: no scale-to-zero, a lower memory suggestion carries a warning. Pins `TestDatabaseRules`.
9. One hot replica among idle ones: no "fewer replicas". Pins `TestHotReplica`.
10. Limits above the node's capacity: over 100% is drawn as such. Pins `TestOvercommit`.
11. A cleanup that frees half the disk: the line is fitted after it. Pins `TestForecastAfterDrop`.
12. Usage that is flat or shrinking: "not growing", no date. Pins `TestForecastFlat`.
13. Categories on one filesystem: one date for the disk, shares per category. Pins `TestSharedFilesystem`.
14. A counter reset in the usage series: ignored. Pins `TestCounterReset`.
15. The query count of the list does not grow with the number of services. Pins `TestQueriesConstant`.

**Cite in commits.** [vpa] [k8s-vpa].

**Exit checks.** Table tests for every rule; a parity test stages a suggestion and sees a normal changeset.

### Wave 6

#### `queries`: saved queries and log-based metrics (D213)

**Scope.** Save a log, trace or metric query on the server, share it with the project, pin it to a dashboard; turn a logs query into a metric (a count, or a number from a field, with a few labels) that can be charted and alerted on; label cardinality capped.

**Owns.** New `core/queries/`, new `core/api/ops_queries*.go`, new files in `web/src/explorer/`. One-line seams in `core/telemetry/pipeline.go` and `cmd/kild/server.go` (the resolver for `release`).

**Design.** Save asks for a name and Only me or Project. Saved queries are a searchable section beside the explorer with a context menu: Run, Rename, Duplicate, Copy link, Pin to dashboard, Create metric, Create monitor, Delete. The chips kept in the browser today are offered for import once. Create metric: count or "number from field", up to three labels with a preview of how many series they make, a name, and a chart of the last hour. References: Datadog's log-based metrics, Google Cloud's log-based metrics, Loki's recording rules, Honeycomb's saved queries.

**Engineering.**
- Saved queries are records (`query.saved`, scope user or project), listed in one query. Dashboards, monitors and release analyses refer to them by id; deleting one that is in use answers 409 with the dependents, the `has_dependents` pattern.
- A log-based metric is a record (`query.metric`) whose filter is the part of a logs query that can be judged one line at a time; anything else is refused with the part named. The telemetry pipeline compiles each metric once, picks the candidates by stream and service first, and aggregates per interval into metric points, as request metrics already do (`core/telemetry/requests.go`). A metric starts when it is created; the preview reads the logs store and stores nothing.
- Each metric has at most `queries.metrics.max_series` series; further label values go to "other" and the metric is marked capped. Matching is CPU only and can never block ingest.
- A shared query is text: it always runs with the viewer's own permissions.

**API and data.** `GET/POST/PATCH/DELETE /v1/queries`, `GET/POST/PATCH/DELETE /v1/projects/{id}/log-metrics`, `POST .../log-metrics/preview`. Metric names `kild_log_<name>`.

**Settings.** `queries.saved.max` 500 per scope; `queries.text.max_bytes` 16 KiB; `queries.metrics.max` 20 per project; `queries.metrics.max_labels` 3; `queries.metrics.max_series` 100.

**Edge cases.**
1. A metric name that collides with a built-in one: refused. Pins `TestMetricNameReserved`.
2. A query with an aggregation turned into a metric: refused, naming the part. Pins `TestMetricFilterSubset`.
3. The field is missing or not a number: skipped and counted as invalid. Pins `TestFieldValue`.
4. A label with ten thousand values: capped at the limit. Pins `TestSeriesCap`.
5. A metric is edited: the series continue and the chart marks the change. Pins `TestMetricEdit`.
6. A restart: at most one interval is lost, and it is documented. Pins `TestIntervalLoss`.
7. Deleting a saved query a dashboard uses: 409 with the dependents; with `detach`, they keep the text. Pins `TestDeleteInUse`.
8. A shared query that names an environment the viewer cannot see: no data, no leak. Pins `TestViewerPermissions`.
9. The browser's chips imported twice: no duplicates. Pins `TestImportDedupe` (vitest).
10. A user is deleted: private queries go, project ones stay. Pins `TestUserDeleted`.
11. Twenty metrics on a busy log stream: the per-line cost stays under the benchmark's bound. Pins `BenchmarkLogMetrics`.
12. A saved query used by a release analysis is renamed: the reference holds. Pins `TestReferenceById`.

**Cite in commits.** D155 and the four products above (read their documentation first; they are in the list to verify).

**Exit checks.** A parity test saves a query, makes a metric from it, feeds log lines and reads the metric through the query language.

#### `uptime`: the rest of uptime checks and status pages (D218)

**Scope.** TCP, DNS and certificate-expiry checks; status page subscriptions by email and webhook (Atom exists); a custom domain; the access-policy mode; publishing the page as static files to a bucket; `kild probe` (Q9).

**Owns.** New files in `core/monitors/` (`check_tcp.go`, `check_dns.go`, `check_cert.go`, a store-free `checks` package), new files in `core/statuspage/` (`subscribe*.go`, `publish*.go`), new `core/api/ops_status_subscribe*.go`, `ops_probe*.go`, `cmd/kild` `probe` (slim CLI too), new files in `web/src/monitors/` and `web/src/statuspage/`.

**Design.** The monitor editor gets a check type control (HTTP, TCP, DNS, Certificate) with the fields of each. The status page settings gain Subscriptions, Custom domain, visibility (Off, Public, Protected) and "Publish a static copy to a bucket". The public page gets Subscribe (email with a confirmation mail, or a webhook). References: Better Stack, Atlassian Statuspage's subscriptions, Uptime Kuma's check types, Upptime's static pages.

**Engineering.**
- The new checks reuse the guarded dialer of the HTTP check (`core/monitors/eval.go:452`), so local addresses stay refused at connect time. TCP: connect, optional send and expect. DNS: a record type and an expected value, with a chosen or the system resolver. Certificate: a handshake with the server name, the chain verified, and a breach when the leaf expires within the threshold; each failure (expired, not yet valid, wrong name, unknown issuer) has its own message.
- Subscribers are records with double opt-in (a confirmation link, unconfirmed ones purged), a one-click unsubscribe header in every mail, and the same answer whether or not an address is already subscribed. Sending is a fan-out of jobs in batches with a rate, deduplicated by update and subscriber; a superseded update that was not sent yet is collapsed. Webhook subscribers go through `core/webhooks` (signed, guarded, retried, disabled after repeated failure).
- Custom domain and Protected: the page becomes a host in the route table through `core/router/edge`, with a certificate like any domain and, when protected, an access policy from `access`.
- Publishing renders the one-document page (D189) and uploads assets first and the index last, on every state change (debounced) and on a timer; the copy shows when it was made and warns when it is old.
- `kild probe run`: a mode of the slim CLI that pulls its checks with a probe token, runs them with the same `checks` package and posts results. While the instance is reachable it also fetches the fallback targets, so if the instance stops answering for the grace period the probe itself posts to those webhooks. A silent probe is "not reporting", never "down".

**API and data.** Monitor fields `checkType`, `host`, `port`, `send`, `expect`, `record`, `resolver`, `expiresWithinDays`. `POST /status/subscribe` (public), `GET /status/confirm`, `GET /status/unsubscribe`, `GET/DELETE /v1/status/subscribers`, `GET /v1/probe/checks`, `POST /v1/probe/results`, `GET/POST/DELETE /v1/probes`.

**Settings.** `monitors.cert.expires_within` 14 d; `monitors.dns.timeout` 5 s; `statuspage.subscribers.max` 10000; `statuspage.subscribers.send_rate` 20 per second; `statuspage.confirm.lifetime` 24 h; `statuspage.publish.interval` 5 min; `statuspage.publish.debounce` 30 s; `probe.poll.interval` 30 s; `probe.down_after` 5 min; `probe.quorum` any.

**Edge cases.**
1. A port that accepts and then says nothing: up unless an expect is set; documented in the form. Pins `TestTCPExpect`.
2. NXDOMAIN, a timeout and a wrong value: three different messages. Pins `TestDNSOutcomes`.
3. Expired, not yet valid, wrong name, self-signed, a port that is not TLS: each named. Pins `TestCertOutcomes`.
4. A check aimed at a local address: refused at connect. Pins `TestLocalRefused`.
5. The same address subscribes twice, and an unknown one unsubscribes: the same answer each time. Pins `TestSubscribeNoEnumeration`.
6. A confirmation link used twice or after it expired. Pins `TestConfirmOnce`.
7. No SMTP: email subscriptions are disabled with the fix. Pins `TestEmailNeedsSMTP`.
8. Ten thousand subscribers and three updates in a minute: batched, rate limited, the middle update collapsed. Pins `TestFanoutCollapse`.
9. Hard bounces or a webhook that keeps failing: the subscriber is disabled. Pins `TestSubscriberDisabled`.
10. The subscribe form under a flood: rate limited, challenged when Cap is linked. Pins `TestSubscribeRateLimit`.
11. The bucket is unreachable: retried, the last successful time shown, an alert after repeated failure. Pins `TestPublishFailure`.
12. A publish is cut after the assets: the old index still works. Pins `TestPublishOrder`.
13. The custom domain is not ready: the page stays on its default address. Pins `TestCustomDomainPending`.
14. The probe cannot reach the instance past the grace period: it posts the fallback itself, once per outage. Pins `TestProbeFallback`.
15. The probe says down and the instance says up: both are shown, labelled by source. Pins `TestProbeDisagrees`.
16. A revoked probe token: the probe stops with the reason. Pins `TestProbeRevoked`.
17. The fallback targets on the probe's disk: mode 0600. Pins `TestProbeFilePerms`.

**Cite in commits.** D187 to D190 and the four products above.

**Exit checks.** Check tests against local listeners; a parity test subscribes with the fake mailer and receives an incident update.

#### `templates`: the template hub and "generate a template from a project" (D215)

**Scope.** A hub page over the bundled index (search, categories, tags, deep links) that opens the existing deploy flow; one bundled JSON index; turning an environment into a template file (Compose plus `x-kild`) with a preview, saved as a file or in the workspace's private list.

**Owns.** New `core/templates/{index,export}*.go`, `templates/index.json` (generated), new `core/api/ops_templates_{hub,export}*.go`, `web/src/templates/hub/`, `web/src/templates/export/`, `cmd/kild` `templates export`.

**Design.** `/templates`: a grid of cards (icon, name, one line, category, service count) that lift on hover, a filter rail (categories, tags), fuzzy search with keyboard navigation, and `/templates/<id>` as a sheet with a small diagram of the services and "Deploy to" an environment, which continues in the form that exists (`web/src/templates/Gallery.tsx`; reuse its parts, do not fork them). Generate: "Save as template" in the environment's context menu opens three steps: choose services; decide each secret (generate a new value, ask the installer, or keep it, with a warning); pin images by tag or digest; then a read-only preview with Copy, Download and Save to workspace. References: Railway's templates and its "generate template from project", Render's blueprints, Coolify's service list, Vercel's template gallery.

**Engineering.**
- `templates/index.json` is generated from each template's `x-kild` metadata by `kild gen-templates-index` (part of `just gen`) and embedded; a test fails when it is stale. `GET /v1/templates` reads the catalog that is already parsed once at start.
- Private templates are records (`template.private`, scope workspace) with a size and a count cap, listed with a Private badge.
- Export reads the head revision: services (image, or repository, branch and root), volumes, databases mapped back to their bundled template, references between services kept as references, files, router rules, layout, notes and groups. Secrets are never written literally unless the user chose "keep": generated ones become `x-kild.generate`, the rest inputs; names and high-entropy values that look like secrets are flagged. Everything goes through a YAML encoder, never string building.
- A round trip (export, render, plan) must equal the original apart from ids and secrets, for every example project.

**API and data.** `POST /v1/environments/{id}/template/export` (preview: YAML and warnings), `POST /v1/workspaces/{id}/templates`, `GET/DELETE /v1/workspaces/{id}/templates/{tid}`.

**Settings.** `templates.private.max` 100; `templates.private.max_bytes` 256 KiB; `templates.hub.enabled` follows the gallery's switch; `templates.export.pin` tag.

**Edge cases.**
1. A variable refers to a service that was not selected: a warning, and it becomes an input. Pins `TestDanglingReference`.
2. A literal secret: never in the output without "keep". Pins `TestSecretsNotExported`.
3. A file mount with secret content: an input. Pins `TestSecretFile`.
4. A service deployed from an upload, with no repository: left out with the reason. Pins `TestUploadService`.
5. A private registry image: exported without credentials, with a warning. Pins `TestPrivateImage`.
6. Custom domains are dropped, generated ones kept as flags. Pins `TestDomains`.
7. Names with YAML syntax in them and multi-line values: encoded safely. Pins `TestYAMLEscaping`.
8. Two services whose names collide once made into Compose keys: made unique. Pins `TestKeyCollision`.
9. An empty selection: refused. Pins `TestEmptySelection`.
10. Export, render, plan: no difference. Pins `TestExportRoundTrip`.
11. A stale index, or a template with no name or category: the build fails. Pins `TestTemplateIndexCurrent`.
12. A deep link to an unknown id: a not-found page with close matches. Pins `TestUnknownTemplate` (vitest).
13. A private template id equal to a bundled one: the private one is prefixed. Pins `TestPrivateIdClash`.
14. Access policy passwords and machine tokens in the environment: inputs. Pins `TestAccessSecrets`.
15. Two hundred services: the export stays under a second. Pins `BenchmarkExport`.

**Cite in commits.** Railway, Render and Coolify (read first; in the list to verify) and [templates.md](templates.md).

**Exit checks.** The round-trip test over every fixture; a parity test exports an environment and deploys the result into an empty one.

### Wave 7

#### `workspaces`: dev workspaces (D212)

**Scope.** A sandbox with a repository volume and an editor, sharing one implementation with coding workspaces: browser editor, VS Code and JetBrains through the SSH gateway; a subset of `devcontainer.json`; optional attachment to an environment's network with a service's variables; prebuilds on push stored as snapshots; idle stop; per-user quotas; forwarded ports with owner-only preview URLs.

**Owns.** New files in `core/coding/` (`workspace*.go`, `devcontainer*.go`, `prebuild*.go`), new `core/api/ops_workspaces*.go`, `web/src/workspaces/`. Reuses `core/sandbox`, the sandbox ports API and `access` for owner-only URLs.

**Design.** Workspaces beside coding tasks: New workspace (repository and branch, size, attach to an environment, editor), a card with its state (the trace spinner while it boots, an idle countdown before it stops), its ports with a lock when private, and Open, Stop, Rebuild, Snapshot and Delete in the context menu. References: GitHub Codespaces (dev containers, prebuilds, idle timeout, port visibility) [codespaces], Gitpod [gitpod], Coder, the dev container reference [devcontainer].

**Engineering.**
- A workspace is the coding workspace with `agent: none`. `devcontainer.json` is read from `.devcontainer/devcontainer.json`, then `.devcontainer.json` [devcontainer], as JSON with comments: `image` or `build`, `postCreateCommand`, `postStartCommand`, `forwardPorts`, `containerEnv`, `remoteEnv`, `remoteUser`, `workspaceFolder`, and features from an allow-list, installed as build layers. Anything else is ignored and listed. Privileged features are refused with the reason.
- Prebuilds: a push to a chosen branch builds the image, runs the create commands in a sandbox and snapshots it, keyed by repository, branch and the hash of the dev container files; the newest push wins; a workspace starts from the newest matching snapshot and pulls.
- Idle: activity is an editor or SSH session, terminal traffic, a forwarded port in use, or a hold (D151). After `workspaces.idle_timeout` it is paused; if resume fails it starts cold from the repository volume and says so.
- Git: a credential helper asks Kild for a short-lived token for that repository through the workspace's own token; nothing is stored in the workspace.
- Quotas per user: running, total and disk.

**API and data.** `GET/POST /v1/projects/{id}/workspaces`, `GET/DELETE /v1/workspaces/{id}`, `POST /v1/workspaces/{id}/{start|stop|rebuild}`, `GET/PUT /v1/projects/{id}/workspaces/prebuilds`.

**Settings.** `workspaces.idle_timeout` 30 min; `workspaces.user.max_running` 2; `workspaces.user.max_total` 10; `workspaces.disk.max` 20 GiB; `workspaces.create.timeout` 30 min; `workspaces.default_image` (a general image); `workspaces.features.allow` (the official features); `workspaces.prebuilds.keep` 3.

**Edge cases.**
1. No `devcontainer.json`: the default image. Invalid JSON: the error with its line. Pins `TestDevcontainerParse`.
2. The create command fails: the workspace stays, in "setup failed", with the log and Retry. Pins `TestCreateCommandFails`.
3. A privileged or unlisted feature: refused with the reason. Pins `TestFeatureAllowList`.
4. Two pushes in a row: one prebuild, for the newest. Pins `TestPrebuildNewestWins`.
5. A snapshot older than the dev container files: rebuilt. Pins `TestPrebuildKey`.
6. A long build with no terminal output: not idle while a hold or CPU use says otherwise. Pins `TestIdleSignals`.
7. Resume fails: a cold start with a notice, the repository intact. Pins `TestResumeFallback`.
8. The quota is reached: what, why and which workspace to stop. Pins `TestQuota`.
9. The user leaves the project: their workspaces stop and are deleted after the grace period. Pins `TestMemberRemoved`.
10. A forwarded port that is not listening, and a preview opened by someone else: a clear page, and the sign-in. Pins `TestPortStates`.
11. No sandbox backend: the feature is unavailable with the fix. Pins `TestNeedsSandboxBackend`.
12. Attaching to a protected environment without the grant: refused. Pins `TestAttachNeedsGrant`.
13. The git token: scoped to the repository, short-lived, absent from the disk. Pins `TestGitCredentialHelper`.
14. The image is for another architecture: it runs emulated and is labelled, or is refused when emulation is off. Pins `TestArchitecture`.

**Cite in commits.** [devcontainer] [codespaces] [gitpod] and D107, D144, D151.

**Exit checks.** A parity test creates a workspace on the fake backend from a repository with a `devcontainer.json`, sees the create command run and a port forwarded.

#### `forgebuild`: `b/gl` and `b/fj` (D216)

**Scope.** GitLab job artifacts and Forgejo or Gitea Actions artifacts as builders with `b/gh`'s contract and settings; the artifact-to-image code in one shared package.

**Owns.** `plugins/builder/internal/artifact/` (moved from `plugins/builder/gh/artifact/`, no behaviour change), `plugins/builder/gl/`, `plugins/builder/fj/`, their entries in the builder picker.

**Design.** The builder picker offers "GitLab CI artifact" or "Forgejo Actions artifact" when the source is on that forge, with `b/gh`'s fields. The deployment links to the pipeline, and a failed pipeline gives a skipped deployment, as with `b/gh`.

**Engineering.**
- `b/gl`: the newest successful pipeline for the commit, the job by name, its artifacts archive [gitlab-art]; a running pipeline is waited for, as `b/gh` waits for a workflow. Credentials come from `g/gitlab` through `plugins/internal/forge`. A redirect to object storage is followed without the token.
- `b/fj`: the run for the commit, its artifacts and the archive [forgejo-pr]; on connect it asks the server's version and refuses an old one by naming the minimum (Q8).
- Both reuse the size caps, the safe extraction and the executable check of the shared package.

**Settings.** As `b/gh`: wait timeout, archive size limit, base image; plus `builders.fj.enabled` off.

**Edge cases.**
1. The pipeline is still running: waited for, then a failure with the fix at the timeout. Pins `TestWaitsForPipeline`.
2. The pipeline failed or was cancelled: a skipped deployment. Pins `TestFailedPipelineSkips`.
3. Several pipelines for one commit: the newest successful one. Pins `TestPicksPipeline`.
4. The job name is wrong: the error lists the jobs. Pins `TestJobNotFound`.
5. The binary path is not in the archive: the error lists the top entries. Pins `TestBinaryNotFound`.
6. Artifacts expired: skipped with "run the pipeline again". Pins `TestArtifactsExpired`.
7. A redirect to another host: the token is not sent there. Pins `TestRedirectDropsToken`.
8. An archive over the limit or a zip bomb: refused. Pins `TestArchiveLimits`.
9. A token without the scope: the message names it. Pins `TestScopeMessage`.
10. 429 with `Retry-After`: honoured. Pins `TestRateLimit`.
11. A Forgejo too old for the API: the minimum version is named. Pins `TestForgejoVersion`.
12. The moved package: `b/gh`'s tests pass unchanged. Pins the existing suite.

**Cite in commits.** [gitlab-art] [forgejo-pr].

**Exit checks.** Both builders pass the `builder` conformance suite against fake forges.

#### `waf`: the managed rule set (D217)

**Scope.** Coraza with the OWASP Core Rule Set inside `n/caddy`: detect-only or block, paranoia level, per-service exclusions; matches in the HTTP logs.

**Owns.** `plugins/ingress/caddy/waf.go` (new), the `waf` check's slot in `core/router/gate`, new files in `web/src/router/`.

**Design.** Settings, Firewall: a switch for the managed rule set, Detect only (default) or Block, a paranoia level with a sentence on what each level costs in false positives, and exclusions. An HTTP log row's context menu has "Exclude rule 942100 for this path". In detect-only the page counts what would have been blocked in seven days. References: Cloudflare's managed rules (log or block, skip a rule), AWS WAF's count mode, the Core Rule Set's tuning guide [coraza-caddy][crs-docker].

**Engineering.**
- Coraza runs as a library in the gate handler chain, after the rules and before the access check. One engine per distinct config (mode, level, exclusions), shared by routes and capped in number, because compiling the rule set is slow and large.
- Bodies are inspected up to a limit and never buffered beyond it; responses are not inspected. A panic or an engine error is recovered and counted, and the request passes or is blocked by `waf.on_error`.
- Matches go to the access line (`gate = waf` and the rule ids, capped). `/.kild/` is excluded.
- Other routers declare `waf` false; the switch is disabled there with the reason (Q7).

**Settings.** `waf.enabled` off; `waf.mode` detect; `waf.paranoia` 1; `waf.body.inspect_bytes` 128 KiB; `waf.body.on_oversize` pass; `waf.on_error` pass; `waf.engines.max` 16.

**Edge cases.**
1. A known attack sample in block mode and in detect-only. Pins `TestBlockAndDetect`.
2. An excluded rule on its path, and the same rule elsewhere. Pins `TestExclusionScope`.
3. An exclusion for a rule id that does not exist: a warning at stage. Pins `TestUnknownRuleId`.
4. A large upload: streamed, inspected up to the limit. Pins `TestLargeUpload`.
5. A WebSocket upgrade: the handshake is checked, the stream is not. Pins `TestWebSocket`.
6. A bad directive after a config change: the previous engine stays and the page reports it. Pins `TestBadConfigKeepsOld`.
7. More distinct configs than the cap: refused at stage with the number. Pins `TestEngineCap`.
8. A panic inside the engine: recovered, `waf.on_error` applies. Pins `TestEnginePanic`.
9. A reload during requests: none is dropped. Pins `TestReloadInFlight`.
10. Added latency at level 1 for a plain GET stays under the benchmark's bound. Pins `BenchmarkWAF`.

**Cite in commits.** [coraza-caddy] [crs-docker].

**Exit checks.** The in-process `n/caddy` test serves a route in each mode against a small attack corpus.

## Sources

Checked on 2026-12-20 means the page was found by search that day and its summary read; it was not read in full. "From memory" means it was not opened: the builder opens it before relying on it, and the claims that matter are in "Facts to verify" in [01-decisions.md](01-decisions.md).

**Checked on 2026-12-20**

| Tag | Source |
|---|---|
| [argo-canary] | Argo Rollouts, Canary: https://argo-rollouts.readthedocs.io/en/stable/features/canary/ |
| [argo-spec] | Argo Rollouts, Rollout specification: https://argo-rollouts.readthedocs.io/en/latest/features/specification/ |
| [caddy-rp] | Caddy, `reverse_proxy` (weighted round robin): https://caddyserver.com/docs/caddyfile/directives/reverse_proxy |
| [cap] | Cap standalone server and its `siteverify`: https://capjs.js.org/guide/standalone/ |
| [gcra-brandur] | Brandur Leach, "Rate Limiting, Cells, and GCRA": https://brandur.org/rate-limiting |
| [gcra-wiki] | Generic cell rate algorithm: https://en.wikipedia.org/wiki/Generic_cell_rate_algorithm |
| [turbo] | Turborepo Remote Cache API: https://turborepo.dev/docs/openapi |
| [grype] | Grype: https://github.com/anchore/grype |
| [grype-targets] | Grype scan targets (SBOM input): https://oss.anchore.com/docs/guides/vulnerability/scan-targets/ |
| [plausible] | Plausible data policy (daily salt, no cookies): https://plausible.io/data-policy |
| [vpa] | "K8s Vertical Pod Autoscaler's Algorithm": https://ttanay.github.io/blog/vpa-algorithm |
| [sqs-vt] | Amazon SQS visibility timeout: https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-visibility-timeout.html |
| [sqs-fifo] | Amazon SQS FIFO delivery logic: https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/FIFO-queues-understanding-logic.html |
| [aws-rot] | AWS Secrets Manager rotation functions: https://docs.aws.amazon.com/secretsmanager/latest/userguide/rotate-secrets_lambda-functions.html |
| [aws-alt] | AWS Secrets Manager alternating users: https://docs.aws.amazon.com/secretsmanager/latest/userguide/tutorials_rotation-alternating.html |
| [gitlab-art] | GitLab Job Artifacts API: https://docs.gitlab.com/api/job_artifacts |
| [forgejo-pr] | Forgejo pull request #12140 (REST endpoints for Actions artifacts), seen in a mirror only: https://git.fb1.uni-bremen.de/davrot/forgejo-aneksajo/commit/e80f8ff69f269bbc6dbf36dc57ddbddaea69e20a |
| [libdns] | libdns: https://pkg.go.dev/github.com/libdns/libdns |
| [cacheprog] | `GOCACHEPROG` protocol: https://pkg.go.dev/cmd/go/internal/cacheprog |
| [go124] | Go 1.24 release notes: https://go.dev/doc/go1.24 |
| [discord-verify] | Verifying Discord interactions (Ed25519): https://hookdeck.com/webhooks/discord/verify |
| [slack-verify] | Slack, verifying requests: https://docs.slack.dev/authentication/verifying-requests-from-slack |
| [fly-proxy] | `fly proxy`: https://fly.io/docs/flyctl/proxy/ |
| [fly-wg] | Fly, "Our User-Mode WireGuard Year": https://fly.io/blog/our-user-mode-wireguard-year/ |
| [netlify-redirects] | Netlify redirect options: https://docs.netlify.com/manage/routing/redirects/redirect-options/ |
| [netlify-rewrites] | Netlify rewrites and proxies: https://docs.netlify.com/manage/routing/redirects/rewrites-proxies/ |
| [cf-kv] | Cloudflare Workers KV limits: https://developers.cloudflare.com/kv/platform/limits |
| [devcontainer] | Dev container reference: https://containers.dev/implementors/json_reference/ |
| [cf-access] | Cloudflare Access, validating its token: https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/authorization-cookie/validating-json/ |
| [diun] | Diun: https://github.com/crazy-max/diun |
| [coraza-caddy] | Coraza's Caddy module: https://github.com/corazawaf/coraza-caddy |
| [crs-docker] | Core Rule Set with Coraza: https://github.com/coreruleset/coraza-crs-docker |

**From memory (open before relying on them)**

[flagger] Flagger's canary analysis; [nginx-split] nginx `split_clients`; [traefik-wrr] Traefik weighted round robin services; [envoy-weighted] Envoy `weighted_clusters`; [vercel] Vercel's rolling releases, firewall, deployment protection and Web Analytics; [cf-rules] Cloudflare's rate limiting and custom rules; [ietf-ratelimit] the IETF `RateLimit` header fields draft; [maxmind] MaxMind GeoLite2's licence; [dbip] DB-IP Lite's licence; [docker-scout] Docker Scout; [buildkit-sbom] BuildKit's SBOM attestations; [oci-referrers] the OCI referrers API; [renovate-docker] Renovate's Docker digest updates; [oauth2-proxy] oauth2-proxy with `auth_request`; [hll] Flajolet and others, HyperLogLog; [nx-cache] Nx's self-hosted remote cache; [bazel-http] Bazel's HTTP cache protocol; [gradle-cache] Gradle's HTTP build cache; [ccache-http] ccache's HTTP storage; [sccache] sccache's storage backends; [external-dns] external-dns' TXT registry; [rfc2136] RFC 2136 and TSIG; [lets-dns01] Let's Encrypt's DNS-01 challenge; [redis-streams] Redis streams and consumer groups; [jetstream] NATS JetStream; [vault-db] Vault's database secrets engine; [etcd-txn] etcd transactions; [cf-pages] Cloudflare Pages' `_redirects` and `_headers`; [discord-interactions] Discord's interaction response deadline and follow-ups; [slack-interactivity] Slack's three-second acknowledgement and `response_url`; [wireguard-go] wireguard-go and its netstack; [tailscale] Tailscale's device list; [stripe-cli] the Stripe CLI's listen and resend; [hookdeck] Hookdeck; [github-redeliver] GitHub's webhook redelivery; [k8s-vpa] the upstream Vertical Pod Autoscaler; [codespaces] GitHub Codespaces; [gitpod] Gitpod.

## Exit (lead, after each wave and after all)

After each wave: `just check` and `just parity` green, the wave's decisions moved from Proposed to their final text, and what could not be verified added to "Facts to verify". After all: `just e2e` green and the Linear issue for P3b updated with what each package built, the edge cases left without a test and why, and what needs real accounts or hardware (Cloudflare, Route 53, Hetzner, DigitalOcean, Discord, Slack, a GitLab and a Forgejo server, a Cap instance, a real WireGuard client, the scanner's real database).
