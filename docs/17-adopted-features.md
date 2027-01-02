# Adopted features

Features the owner moved from [16-feature-ideas.md](16-feature-ideas.md) into the plan on 2026-12-09. Each entry says what it is, how it is switched on, what can be configured, and what it is built on.

**Phase tags.** `P2b`, `P3b` and `P4b` mean "second wave of that phase": work that starts only after the phase's exit criteria pass and before the next phase starts. This keeps the golden path and Railway parity from being delayed by extras. See [15-roadmap.md](15-roadmap.md).

**Common rules**

- Everything here is off until someone turns it on, unless stated otherwise. Admins can hide any of them instance-wide with a platform feature flag.
- Settings live in the environment document, so they are staged, diffed, rolled back and written to the IaC file like any other setting.
- Every action is available in the API, the CLI and MCP, and is checked by the same `can()` permission call.

## New component kinds these features add

| Prefix | Kind | Chosen per | First-party components | Phase |
|---|---|---|---|---|
| `dns` | DNS provider | Domain or project | `cloudflare`, `route53`, `hetzner`, `digitalocean`, `rfc2136` | P3b |
| `chat` | Chat platform | Workspace or project | `discord`, `slack` | P3b |
| `q` | Queue store | Queue resource | `builtin`, `nats`, `redis` | P3b |
| `kv` | Key-value store | KV resource | `builtin`, `redis` | P3b |

## Deploying

### Release strategies: blue-green and canary (P3b)

Off by default. The default strategy stays `rolling` (health-gated cutover with overlap and drain).

| Setting | Options |
|---|---|
| `strategy` | `rolling`, `blue-green`, `canary` |
| Blue-green | How long the old set is kept for instant switch-back; manual or automatic switch; a private preview URL for the new set before switching |
| Canary steps | A list of weight and duration pairs, for example 5% for 10 minutes, 25% for 10 minutes, 100% |
| Analysis | Error rate, latency percentile, restart count, or any saved telemetry query, each with a threshold. Compared against the old version over the same window |
| Gates | Automatic promotion, or a manual gate at any step |
| On failure | Automatic rollback, or pause and notify |
| Routing | Sticky by cookie or header; a header that always routes to the canary, for testers |

- Needs the router capability `weighted_backends`. A router that lacks it shows the strategy as unavailable instead of failing at deploy time.
- TCP and UDP services get blue-green only.
- The pre-deploy command runs once, before the first step. The UI warns that both versions run against the same database during a canary.

### Approvals and freeze windows (P2b)

Off by default, configured per environment.

| Setting | Options |
|---|---|
| Approvers | Named users or roles; how many are needed; whether the author may approve their own change |
| What needs approval | Any of: manual deploys, git pushes, automatic updates, assistant changesets, IaC applies, destructive changes only |
| Expiry | A pending approval lapses after a set time |
| Freeze windows | Calendar rules with a time zone, per environment or workspace ("no deploys Friday 16:00 to Monday 08:00") |
| Break glass | A role that may override with a written reason; always audited and notified |

A deployment that needs approval sits in `Waiting` with the reason shown. Approval can be given in the dashboard, the CLI, a chat platform, or on GitHub (see below).

### Approve from GitHub (P2b)

A per-project flag on the `g/github` binding, off by default.

- Kild keeps **one comment per pull request**, edited in place: status per service, preview URLs, and anything waiting for approval. The comment is always on; the flag only adds the approval part.
- Pending approvals appear as a check run with **Approve** and **Reject** buttons.
- An approval counts only if the GitHub user has write access to the repository **and** is linked to a Kild user who holds the approve permission. A project setting can relax the second half to "repository write access is enough".
- It covers both deploy approvals and the approval a fork pull request needs.
- Other forges get the same once their provider declares the capability.

### Scheduled deploys (P2b)

Off by default.

- Any staged changeset can be given an `applyAt` time with a time zone, then cancelled or rescheduled.
- At that time the changeset is validated again. If the environment changed in between, a setting chooses between "rebase and apply" and "fail and notify".
- Deploy windows: an environment can accept deploys only inside set hours; anything outside queues until the window opens.
- Works together with approvals: approval is collected before the scheduled time.

### Service dependencies (P2b)

`dependsOn: [{ service, condition }]` with conditions `started`, `healthy` and `completed`. It is the same shape as Compose, so Compose import maps onto it directly.

- Used for start order when an environment is applied, booted, woken or restored, and reversed for stopping.
- A sleeping dependency is woken first.
- Cycles are rejected when the change is staged.
- Deleting a resource others wait for is caught when the delete is staged, not at Deploy: the API answers 409 `has_dependents` with the waiting resources in `dependents`, and `removeDependencies: true` (on the delete or the bulk delete) drops the dependency from them in the same draft. The dashboard asks first, listing each one and what it waits for ("Remove the dependency and delete"); Undo restores both. What was never deployed has no delete to stage: it goes at once and without Undo, so the dashboard says that and asks first, for one service and for a selection. A queue or a key-value store says how much it holds and how long that is kept. All of it is one question, however many are deleted and whichever reasons there are (D510), and the message afterwards says what is staged and what is gone. A multi-delete runs dependents first, so a set that waits on itself needs no prompt.
- A dependency that failed with nothing of it running fails its waiting dependents at once, transitively, naming it ("MinIO failed, so this didn't start"); the card shows "MinIO failed". When it runs again, they redeploy by themselves (D80). `gates.dependencies.on_failure: wait` keeps waiting instead; `gates.dependencies.redeploy` off leaves redeploying to you.
- Drawn as its own arrow style on the canvas. A variable reference to another service suggests the dependency with one click.

### File mounts (P2, shared files and live reload P2b)

Mount a single file into a service at any path, for config files such as `nginx.conf`, `redis.conf` or a certificate bundle. The content always comes from Kild; a user still can never name a host path.

| Setting | Options |
|---|---|
| `path` | Absolute path inside the workload. It may replace a file that exists in the image; missing parent directories are created |
| Content | Text written in the dashboard, an uploaded file (binary allowed), the value of a variable or secret, or a shared file |
| `template` | On by default: `${{ ... }}` references are filled in by the variable engine, exactly as in variables. Off for files whose own syntax would clash. Nothing else in the file is interpreted |
| `mode`, `user`, `group` | Default `0444`, owned by the workload's user |
| `onChange` | `redeploy` (default), or live reload: rewrite the file and send a signal or run a command |

- **Shared files** live at project level and can be mounted into several services, each at its own path. Editing one stages a change for every service that mounts it.
- **Versioned like everything else**: files are part of the environment document, so they are staged, diffed line by line, rolled back and copied into PR environments. Secret values are masked in diffs and previews.
- **How it is mounted**: the agent renders the files for each deployment and mounts each one read-only. Files that contain secrets are rendered to memory, never to disk. Per backend: a bind mount on `c/container` and `c/gvisor`, written by the guest agent on `c/microvm`, a ConfigMap or Secret with a sub-path on `c/kubernetes`.
- **Limits**: 1 MiB per file and 64 files per service by default, both admin settings. The path cannot be under `/proc`, `/sys` or `/dev`.
- **Live reload hazard**: a single-file mount keeps pointing at the old file if the file is replaced by renaming, so live reload rewrites in place and is offered only on backends that declare it. `redeploy` works everywhere.
- **On the canvas**: each mounted file is a footer tab under the service, like a volume (D46; layout in 18-ui-design.md, "Volume attachment").
- **Volumes too**: a volume mount accepts a `subPath`, which may be one file or one directory of the volume, for files the app itself writes.
- **Compose import**: top-level `configs` and `secrets` map to file mounts. A bind mount of a single file from the repository (`./nginx.conf:/etc/nginx/nginx.conf`) is imported as a file mount with that file's content instead of being dropped.
- **Everywhere else**: a "Config files" tab on the service with an editor, variable completion and a preview of the rendered result; `files:` in the IaC file, inline or as `file: ./path`; `x-kild` files in templates; `kild mounts ls|get|set`. (The "Files" tab and `kild files` are the file browser, below.)

### File browser (P2)

A file manager in the dashboard for a running service's filesystem and for any volume, like Railway's.

- **Where**: a "Files" tab on each service, with a replica picker, and on each volume. A volume can be browsed while no service is using it.
- **Listing**: name, size, modified time, mode and owner, with a breadcrumb, sorting, a name filter, a refresh button, and a toggle for hidden files. Mounted volumes and config files are badged in the tree.
- **Actions**: upload (drag and drop, folders, large files in chunks), download a file or a folder as an archive, new file and folder, rename, move, delete, change mode.
- **Viewing and editing**: text files open in the editor up to a size limit; images and other common types get a preview; everything else is download-only.
- **How it works**: one `Files` call in the backend contract (list, stat, read, write, make directory, rename, remove, all streamed). The same call already has to exist for SFTP on the SSH gateway and for the sandbox file API, so the browser adds a UI, not a new mechanism. It does not go through a shell, so it works on images that have none.
- **Lost-changes warning**: anything written outside a volume disappears on the next deploy. The browser says so in a banner and marks which paths are persistent.
- **Databases**: opening a database's volume shows a warning before any write, because editing live database files corrupts them.
- **Permissions**: read and write are separate permissions. An environment can be set to read-only browsing. Every upload, download, edit and delete is written to the audit log.
- **Secrets**: mounted config files that contain secrets show as present but masked unless the user may reveal secrets.
- **Limits**: confined to the workload's root; `/proc`, `/sys` and `/dev` are listed but not opened; the upload size limit is an admin setting.
- **CLI**: `kild files ls|cat|cp|rm`, with `cp` working in both directions.

### Automatic updates for deployed apps (P2b)

One update engine with three sources: an image tag, a base image (see "Base image watch"), and a template version.

| Setting | Options |
|---|---|
| Track | Semver range (patch, minor, any), a tag pattern, or the digest behind a moving tag |
| Mode | Notify only, stage a changeset for review, or apply automatically |
| When | Any time, or inside a maintenance window |
| Before updating | Volume snapshot, database backup, both, or nothing |
| Soak | How long the new version must stay healthy before the update counts as done |
| On failure | Roll back the deployment; optionally restore the snapshot as well |
| Skip list | Versions to ignore |

Defaults can be set per project and overridden per service. Each update shows the old and new version, the changelog link when the image declares one, and the snapshot it took.

## Environments and data

### Database branching (P2b)

Off by default, turned on per database. Needs a volume driver with copy-on-write clones (`v/btrfs`, `v/zfs`).

- With branching on, a PR environment's database starts as an instant clone of the base environment's latest snapshot. With it off, the database starts empty.
- Per database: which environment to branch from, snapshot age limit, a hook that runs after cloning (for scrubbing data), and whether to rotate the credentials in the clone (default yes).
- Also available by hand: "branch this database into environment X".
- Fork pull requests never get a branch of real data.

### Environment history and time travel (P2b view, P4b data)

- **P2b**: a timeline on every environment. Scrubbing it shows the canvas, settings, variables (names and changed markers, not secret values) and deployments as they were at that moment. It is read from the revision chain, so it costs almost nothing to build. "Restore settings" creates a normal changeset.
- **P4b**: going back with the data too (D379), using snapshots and point-in-time recovery: as a copy, or in place with an undo. Offered only when every stateful resource in the environment can do it or is marked to stay as it is; otherwise each one that can't is named, with its fix.

### Environment lifetimes (P2b)

- A lifetime (delete after N days) or an idle limit (after N days without deploys or traffic) per environment.
- A project-wide default for PR environments.
- On expiry: sleep, or delete with an optional final backup.
- A warning goes out beforehand with an "extend" action. Protected environments cannot have a lifetime.

### Sleep schedules (P2b)

- Sleep and wake times per environment, with a time zone and weekday rules.
- Sleeping stops workloads and keeps volumes. Databases stop last and start first, using service dependencies.
- Per service: exclude from the schedule, or allow wake-on-request during sleep hours.
- "Wake now for N hours" overrides the schedule once.

## Networking and access

### Access policies in front of a service (P3b)

Optional per service, enforced by the router before the request reaches the app. The check is one endpoint in the core that every router calls, so behaviour is the same on Caddy, nginx, Traefik and Envoy.

| Setting | Options |
|---|---|
| Method | Shared password, emailed code, Kild account (project members or chosen users), single sign-on, Tailscale identity (with `n/ts`), IP allow-list, bearer token for machines |
| Scope | Whole service, one domain, or a path pattern |
| Bypass | Paths that stay public, for example webhooks and health endpoints |
| Session | Length, and whether it is shared across the project's services |
| Identity | Optionally pass the signed-in user to the app as signed headers |

A project can set a default, for example "every PR preview needs a Kild login". Sign-ins are written to the audit log.

### Join an environment's network from a laptop (P3b)

`kild connect <environment>` puts a developer's machine on the environment's private network, so local code talks to the real database by its `.internal` name.

- WireGuard, terminated on the agent. Two client modes: full tunnel (needs admin rights; Wintun on Windows) and no-privilege mode, which exposes chosen services as local ports.
- Off by default per environment. Needs the `environment.connect` permission; protected environments need an explicit grant.
- One peer per user and device, with short-lived keys and a visible list of connected devices that can be revoked.
- `kild connect --as <service>` also loads that service's variables into the local shell.
- Default UDP port 51820, configurable. A relay over HTTPS for networks that block UDP comes later.

### Temporary share links (P3b)

A public URL for a private service or port that expires by itself.

- Default lifetime one hour; the maximum is an admin setting. Revocable at any time.
- Optional password or access policy, and an optional use limit.
- A random name under the instance's automatic domain. Created from the dashboard or `kild share`.
- Admins can switch the feature off. Every link is audited.

### Router rules (P2b; challenge and rate limit in P3b)

Ordered rules per service that act on a request before it reaches the app, like Railway's edge rules. Empty by default.

**Model.** Rules run top to bottom on every request to the service's domains. The first matching rule with a terminal action decides the outcome. Non-terminal actions apply and the request carries on down the list. If nothing terminal matches, the request continues to the service.

| Part | Options |
|---|---|
| **When**: field | Path, host, method, query parameter, header, cookie, client address, country, user agent |
| **When**: operator | Equals, matches (glob such as `/admin*`), starts with, ends with, contains, regular expression, in list, in address range, exists, and the negation of each |
| **When**: combining | `And` and `Or`, with nested groups |
| **Then**: terminal | **Block** (status code, default 403, optional response body), **Redirect** (status code and target, with captured parts of the path), **Challenge**, **Respond** (a fixed status, headers and body), **Rate limit** (reject over the limit) |
| **Then**: non-terminal | **Override caching** (set, extend or bypass), **Rewrite** the path, **Set or remove headers** on the request or the response, **Route** to another service in the environment |
| Per rule | Name, on/off switch, position |

- **Editor**: the flow layout from Railway: "Incoming request" at the top, the rules as cards in order, "No match: request continues to your service" at the bottom. Drag to reorder, a switch per rule, a badge showing each rule's action, and "Edit as JSON".
- **Try a request**: type a method, URL and headers and see which rule would match and why, before saving. The core has its own evaluator for the rule format, so this needs no running router.
- **Hit counts**: the HTTP log records which rule matched, so each rule shows how often it fired and links to the matching requests.
- **No fixed limit of three.** The limit per service is an admin setting, default 50.
- **Staged and versioned**: rules are part of the environment document, so they are diffed, rolled back, copied into PR environments and written to the IaC file.
- **Portable across routers**: rules are stored in a neutral format and compiled to each router's own configuration. A router declares which fields and actions it supports; a rule it cannot run is rejected when the change is staged, not at deploy time.
- **Challenge** shows a proof-of-work or captcha page served through a Cap instance (next section); it can instead require an access policy sign-in.
- **Override caching** always sets the caching headers, which is what a CDN in front (for example through `n/cf`) obeys. Where the router declares the `cache` capability, it also caches at the router.
- **Order of everything at the router**: trusted client address, then router rules, then the firewall rule set, then the access policy, then wake-on-request and the service.

The address and country rules and the rate limits in the firewall section are router rules with those actions, not a second mechanism.

### Challenges with Cap (P3b)

Kild does not write its own proof-of-work or captcha. Challenges are done by [Cap](https://capjs.js.org), an open-source, self-hosted proof-of-work captcha, deployed on Kild like any other app.

- **Deploying it**: a bundled `cap` template (Cap's standalone server, a volume, a generated admin key). The rule editor offers it in place: choosing the Challenge action with no Cap linked shows "Deploy a Cap instance" and wires it up in one step.
- **Linking**: a challenge provider is bound like a component: set once for the instance, a workspace or a project, and inherited below. It can be a Cap deployed by Kild or an existing Cap given by URL and keys. Kild creates a site key per service through Cap's API where that is possible, and otherwise uses one key per project.
- **Flow**: a challenged request without a valid clearance cookie gets an interstitial page with the Cap widget. The browser solves it, Kild verifies the token with Cap over the private network, sets a signed clearance cookie and returns the visitor to the page they asked for. The router never talks to Cap itself, so this works on every router.

| Setting | Options |
|---|---|
| Mode | Automatic (solved in the background) or a visible "verify" checkbox |
| Difficulty | Cap's challenge parameters, per rule |
| Clearance | Lifetime of the cookie; optionally tied to the client address |
| Allowed without challenge | Verified search crawlers, chosen addresses, requests carrying a valid API token |
| If Cap is unreachable | Let requests through and alert (default), or block |
| Page | Text and branding, using the custom error page mechanism |

**Where challenges can be used**

- The Challenge action in router rules.
- Rate limits: "challenge when over the limit" as a softer choice than rejecting.
- Access policy sign-in pages (password, emailed code) and password-protected share links, to slow guessing.
- Kild's own login, sign-up and invite pages, as an admin setting.
- The user's own apps: the Cap resource exports its URL, site key and secret as variables, so a service's forms can use the same instance by reference.

Limits: a challenge needs a browser, so it suits pages and not APIs. A non-browser request to a challenged route gets a 403 with a header saying why, and the rule editor warns when a challenge rule covers a path that looks like an API.

### Web application firewall and rate limits (P3b)

Off by default, per service or route. Routers declare which parts they support (`rate_limit`, `ip_rules`, `waf`).

| Part | Settings |
|---|---|
| Rate limits | Key (client IP, header, token), rate, burst, action (reject or delay) |
| IP and country rules | Allow and deny lists; country rules need a GeoIP database the admin supplies |
| Bot rules | Known crawler lists; block, allow or rate-limit |
| Request limits | Body size, header size, timeouts |
| Rule set | Coraza with the OWASP Core Rule Set: detect-only or block, paranoia level, per-service rule exclusions |

Blocked and flagged requests appear in the HTTP logs with the rule that matched. The client address is taken only from proxies the exposure component declares as trusted.

### DNS providers (`dns/*`, P3b)

A component kind. Contract: `ListZones`, `UpsertRecords`, `DeleteRecords`, `Capabilities`. First-party components wrap the `libdns` provider packages, which the embedded Caddy already uses for certificate challenges.

- Adding a custom domain creates and verifies its records with no copy and paste.
- Wildcard certificates through DNS challenges.
- Automatic domains under the owner's own zone, for example `*.apps.example.com`.
- Records are removed with the domain. Each one carries an ownership marker, so Kild never touches a record it did not create. Drift is reported.

### Bring your own certificate (P2b)

- Upload a certificate and key (the key is stored as a secret), or generate a signing request in the dashboard.
- Cloudflare origin certificates are created through the API when `n/cf` or `dns/cloudflare` is mounted.
- Each domain chooses automatic or uploaded. Expiry alerts for uploaded ones.

### Custom error and maintenance pages (P2b)

- Per service, with a project default: pages for upstream errors, "waking up", "deploying", "building" (D86: a deploy on its way and nothing serving), "deploy failed" (D86) and maintenance; shown to browsers only, programs get the plain status. Kild's own pages share one design and retry by themselves (docs/06-networking.md "Router pages").
- Edited in the dashboard or uploaded; a few placeholders (service name, request id, retry time).
- Maintenance mode is a toggle, schedulable, with a bypass for chosen addresses or signed-in users.
- Served by the router from the core, so they work while the app is down.

## Observability and operations

### Analytics from the router (P3b)

Per web service, built on the HTTP logs with no script in the page.

- Requests, visitors (estimated from a hash of address and user agent with a salt that changes daily; no cookies), top paths, referrers, status codes, latency percentiles, countries when a GeoIP database is supplied.
- Known bots are separated out, by the counting filters below.
- Hourly rollups are kept for 13 months by default, separately from raw log retention.

#### Counting filters: allowlist and blocklist (D38)

Per service, which requests count in analytics. Filtered requests are still served and still in the HTTP logs; they are only kept out of the counts.

- **Two lists.** *Exclude* (blocklist): matching requests are not counted. *Always count* (allowlist): matching requests are counted even if an exclude rule matches. A per-service mode `count: all-except-excluded | only-allowlisted` covers the strict case.
- **Rule kinds**: user-agent (substring, exact, or regex), IP address, CIDR range (IPv4 and IPv6), and ASN when a GeoIP ASN database is supplied. The input box recognises an address or range and picks the kind itself.
- **Presets, added with one click**, each a named, versioned bundle shipped with Kild and updated with releases (the service records which version it uses and shows "preset updated" with a diff):

| Preset | Matches | On by default |
|---|---|---|
| Search engines | Googlebot, Bingbot, DuckDuckBot, YandexBot, Baiduspider, Applebot, Sogou, Seznam, Naver Yeti, Qwant; plus the IP ranges Google, Bing and Apple publish, with optional reverse-DNS verification to catch fakes | Yes |
| AI crawlers | GPTBot, ChatGPT-User, OAI-SearchBot, ClaudeBot, Claude-User, Claude-SearchBot, PerplexityBot, Perplexity-User, CCBot, Bytespider, Amazonbot, meta-externalagent, cohere-ai, Diffbot, MistralAI-User | Yes |
| Social media embeds | Link-preview fetchers: facebookexternalhit, Twitterbot, LinkedInBot, Slackbot-LinkExpanding, Discordbot, TelegramBot, WhatsApp, Pinterestbot, redditbot, Mastodon, Embedly, Iframely | Yes |
| SEO tools | AhrefsBot, SemrushBot, MJ12bot, DotBot, rogerbot, Screaming Frog | Yes |
| Uptime monitors | UptimeRobot, Pingdom, StatusCake, Better Stack, and Kild's own uptime checks and healthchecks | Yes |
| Kild internal | The instance's own addresses, preview screenshots, the activator's wake probes | Yes |
| Non-browser user agents | curl, Wget, python-requests, urllib, aiohttp, httpx, Go-http-client, Java, okhttp, axios, node-fetch, undici, PostmanRuntime, Insomnia, HTTPie, libwww-perl, an empty user agent | No (APIs get this traffic legitimately) |
| Headless browsers | HeadlessChrome, PhantomJS, default Puppeteer and Playwright agents | No |
| Feed readers | Feedly, Inoreader, NewsBlur, generic RSS fetchers | No |
| Private networks | Loopback, RFC 1918, CGNAT and Tailscale `100.64.0.0/10`, the environment's own network | No |
| My visits | The viewer's current address, added as one rule ("Exclude my visits") | No |

- **Defaults** are a setting (`analytics.filters.default_presets`) at instance, workspace and project scope, so a new service starts with the team's choice. Filters can be copied to other services or set as the project default from the context menu.
- **Shows its work.** The analytics page reports filtered traffic as its own figure with a breakdown by preset or rule ("1,204 filtered: AI crawlers 900, search engines 304"). A **test box** takes a user agent or address and shows which rule matches. Before saving, a **preview** says what share of the last 7 days the change would have filtered.
- **Retroactive.** A change applies to new traffic; "Recount" rebuilds the rollups for as far back as the raw HTTP logs still go.
- **Context menus** on the top user agents, top addresses and referrers tables: Exclude this user agent, Exclude this address, Exclude this /24 (or /48), Always count.
- **Where it runs.** Rules are compiled once (Aho-Corasick for substrings, a prefix trie for ranges) and applied in the analytics ingest pipeline, never in the router's request path. Matching uses the raw address before it is hashed for visitor counts; raw addresses are not stored in rollups.
- **Stored in the environment document**, so filter changes are staged, diffed and synced between environments like any other setting, and are available through the API (`GET /v1/analytics/presets` lists the bundles). The number of rules per service is capped by a setting.

### Right-sizing suggestions (P3b)

- Compares each service's limits with its actual use over the last seven days.
- Suggests lowering or raising memory and CPU limits, changing replica counts, and enabling scale-to-zero for idle services. An out-of-memory kill always produces a "raise" suggestion.
- One click stages the change. Suggestions can be dismissed per service. Nothing is applied automatically.

### Uptime checks and status pages (P3b)

- Checks: HTTP (status, keyword, latency), TCP, DNS and certificate expiry, at a chosen interval.
- A status page per project: public or behind an access policy, on a custom domain, with chosen services as components, 90 days of history, incidents (opened automatically by monitors or written by hand), and subscriptions by email, RSS and webhook.
- A check run from the same server cannot see that server going down. Two answers: a `kild probe` agent run somewhere else, or a peer instance from the fleet view. The status page can also be published as static files to any bucket so it survives an outage.

### Cron monitoring (P2b)

- For Kild cron jobs, built in: missed run, failed run, overrun, unusual duration.
- For jobs running anywhere else: a heartbeat URL with start, success and fail pings, an expected schedule and a grace period.
- Alerts go through the normal alert pipeline.

### Saved queries and log-based metrics (P3b)

- Save a log or trace query, share it with the project, pin it to a dashboard.
- Turn a query into a metric (count or a number extracted from a field, with a small set of labels), then chart it or alert on it. Label cardinality is capped.

### Error grouping (P4b)

- Stack traces in logs are joined across lines, fingerprinted and grouped into issues with counts, first and last seen, and the deployment that introduced them.
- "New in this deployment" is shown on the deployment page and can alert.
- Issues can be assigned, resolved and ignored.
- Later option: accept events from error-reporting SDKs directly.

### Capacity planner (P3b)

- Per node: capacity against the sum of limits, reservations and real use.
- "Will it fit": simulate adding a service or template before deploying it.
- Disk forecast for volumes, registry, build cache and telemetry, with days until full.

### Memory pressure policy (P2b)

- Priority classes per service or environment: critical, normal, low. Production defaults to higher than PR environments.
- Mapped to cgroup memory protection and kill priority, with memory reserved for Kild itself.
- A proactive step: when host memory pressure crosses a threshold, Kild sleeps the lowest-priority environments before the kernel starts killing processes. Order and thresholds are configurable.
- Each action is recorded and notified: "stopped X to protect Y".
- Since D417 and D418 (P4b) little free memory alone stops nothing. A service sleeps only if programs also wait for memory or it is about to run out, after gentler steps (move unused memory to swap, let builds wait, stop what is only paused while it sleeps, pause a sandbox nobody uses), and only one whose own memory helps. That goes for every machine, each looked at alone. Free swap counts as room where Kild manages it (D408), so fewer services sleep.

### OOM kill threshold (P2b)

A soft memory limit with a separate, higher kill line: the service is held to the memory you set, but is only killed if it goes past a second threshold.

- **Switch**: "OOM kill threshold" under the service's memory limit, off by default. When on, two values: **Memory limit** (what the service may use) and **Kill at** (must be above the limit; a size or a percentage over it, e.g. `+25%`). Both are staged settings like every other limit.
- **How it works (cgroup v2)**: the limit becomes `memory.high`, the kill line becomes `memory.max`. Above `memory.high` the kernel does not kill: it reclaims the service's page cache and slows its allocations (throttling) to push it back under. Only crossing `memory.max` triggers the OOM killer. `memory.oom.group` is set so a kill takes the whole workload down cleanly instead of one random process. How much of it may go to swap is a limit of its own (`memorySwap`, D409): over the soft limit cold memory moves there first, and without swap the service only gets slower.
- **Telling the process**: the service sees its limit, not the kill line. `KILD_MEMORY_LIMIT` and `KILD_MEMORY_KILL_AT` are set, and runtimes that size their heap from the cgroup (JVM, Node, Go's `GOMEMLIMIT`, .NET) get the limit through their own variables when the toggle "Size runtimes to the limit" is on (default on): `GOMEMLIMIT`, `NODE_OPTIONS=--max-old-space-size`, `JAVA_TOOL_OPTIONS=-XX:MaxRAMPercentage`, `DOTNET_GCHeapHardLimit`. Without this they would read `memory.max` and plan for the kill line. Since D419 (P4b) they get them with every limit, and a service without one is told what its machine can spare (docs/20, "What programs are told").
- **Seeing it**: the memory sparkline draws both lines; time spent over the limit (from `memory.events` `high` counts and memory PSI) shows as a "throttled" band. A service that stays over the limit for a configurable time gets a warning on its card and a notification ("api has been over its 1 GiB limit for 10 min, slowed down; raise the limit or check for a leak"). A kill shows on the deployment as "Killed: over the 1.25 GiB kill line", distinct from a crash.
- **Rules**: Kill at > limit, both ≤ the node's allocatable memory and the project quota; the kill line counts against quotas and the capacity planner, the limit counts for placement. Works with the memory pressure policy: under host pressure, services over their limit are reclaimed and slept first.
- **Backends** report it as a capability (`memorySoftLimit`): `c/container` writes `memory.high`/`memory.max` directly; `c/docker` with Podman uses `--cgroup-conf memory.high=…`; Docker has no `memory.high` flag, so there it is unsupported and the toggle is disabled with the reason; `c/kubernetes` needs the MemoryQoS feature; `c/microvm`/`c/kvm` map the limit to a balloon target and the kill line to the VM's memory. On cgroup v1 hosts it is unsupported.

### Fleet view (P4b)

Several Kild instances in one dashboard. This is not multi-node: each instance stays independent.

- One instance keeps a list of peers with a token for each. The browser talks to each peer's API directly, so there is no central service.
- Combined health, versions, alerts and search; upgrade peers from one place.
- Peers can run uptime probes for each other.
- The CLI already has contexts; this adds the same list to the UI.

## Security and maintenance

### Image vulnerability scan (P3b)

- After each build or pull, a job produces a bill of materials and scans it. The scanner sits behind an internal interface (Syft and Grype first).
- Results attach to the deployment. The bill of materials is stored next to the image in the registry and can be exported as SPDX or CycloneDX.
- Stored bills of materials are re-checked daily against new advisories without rescanning images.
- Policy per project: ignore, warn, or block deploys above a severity (default warn). Ignore entries carry an expiry date.

### Base image watch (P3b)

A source for the update engine. Kild records the base image digest of each build. When the upstream tag moves, the service is rebuilt according to its update policy: notify, stage, or rebuild and deploy with the same safety steps as any automatic update.

### Secret rotation (P3b)

| Rotator | What it does |
|---|---|
| `random` | Regenerates a generated secret |
| `database` | Creates a second credential, switches the variable, redeploys dependents, checks health, and drops the old credential after a grace period |
| `hook` | Calls a function or webhook that rotates an external credential |

- Schedule per secret, or "rotate now".
- Dependents are redeployed in dependency order. The old value stays valid until the new one is confirmed.
- Secrets that cannot rotate themselves get an age warning.

## Developer experience

### Tool caches (P3b)

Remote caches for build tools, served by the core's cache gateway and stored through the bound `bc/*` component. The `bc` contract gains blob `Get`, `Put` and `Stat`; every tool protocol is a thin adapter over those.

| Tool | Protocol |
|---|---|
| Turborepo | Remote cache HTTP API |
| Nx | Self-hosted remote cache HTTP API |
| Bazel | HTTP cache first; remote-execution gRPC cache later, which also covers Buck2 and Pants |
| Gradle | HTTP build cache |
| Maven | Build-cache extension over HTTP |
| sccache (Rust, C, C++) | WebDAV or the S3 gateway |
| ccache | HTTP remote storage |
| Go | `GOCACHEPROG`, with a helper shipped as `kild cacheprog` |
| Package managers (npm, pnpm, yarn, bun, pip, uv, cargo, Go modules, Maven, Gradle, Composer, Bundler, NuGet) | Persisted cache mounts in builds, filled from archives where they are empty (D470); optional pull-through proxies for the package registries later |

- **Injection**: the builder detects the tool and injects the endpoint and a short-lived token as build secrets. Nothing to configure in the repository.
- **Outside Kild**: `kild cache env` prints the same settings for a laptop or an external CI job, using a personal or project token.
- **Poisoning rule**: only builds of protected branches write to the shared scope. PR builds read from it and write to their own scope. Fork builds get no cache.
- **Scoping, quotas and pruning** follow the build cache rules. The cache screen shows size, hit ratio and time saved per tool.
- Each adapter can be switched on or off per project.

### Dev workspaces (P3b)

A sandbox with a repository volume and an editor. A coding-agent workspace is the same thing with an agent CLI added, so they share one implementation.

- Editor: in the browser, or VS Code and JetBrains remote sessions through the SSH gateway.
- Reads `devcontainer.json` (image, post-create command, forwarded ports, a subset of features).
- Optionally attached to an environment's private network with a service's variables.
- Prebuilds on push, stored as a snapshot. Stops when idle. Per-user quotas.
- Forwarded ports get preview URLs limited to the workspace owner by default.

### Inbound webhook inspector (P3b)

- Per service and path pattern: record incoming requests (headers and body up to a size limit, with secret headers masked), kept for a set time or count.
- Replay a recorded request to the same service, to another environment, or to a laptop through `kild connect`.
- Standalone capture URLs with nothing behind them, which forward to chosen targets with retries.
- Replays keep the original signature headers. Providers that sign a timestamp will reject old replays; the viewer says so.

### Chat operations (`chat/*`, P3b)

A component kind, so anyone can add a platform. `chat/discord` and `chat/slack` are first-party.

- Contract: `Send`, `Update`, a stream of interactions (commands and button presses), and `LinkIdentity`.
- The commands belong to the core, so they are identical on every platform: status, deploy, rollback, a log excerpt, sleep and wake, approve and reject, ask the assistant.
- A chat user is linked to a Kild user once. Every command is checked with that user's permissions.
- A channel can subscribe to a project. Every `chat/*` instance is also a notification target next to the built-in email and webhook channels.

### Architecture export and canvas notes (P2b)

- Export the canvas as an image, a Mermaid diagram or JSON, from the dashboard or `kild export diagram`.
- Notes, text labels, frames and links on the canvas, in Markdown. They live in the layout part of the environment document, so editing them never triggers a deploy.

## Workloads

### GPU (P4b)

Offered only where the backend declares the `gpu` capability.

| Backend | How |
|---|---|
| `c/container` | NVIDIA: Container Device Interface. AMD and Intel: the card's devices, without a toolkit |
| `c/kvm` | PCI passthrough |
| `c/kubernetes` | The cluster's device plugin |
| `c/gvisor` | Its GPU proxy, for NVIDIA with the driver versions it supports |
| `c/docker` | Open: it runs in the server, which cannot see the driver ([36-p4b-build.md](36-p4b-build.md), `gpu`) |
| `c/microvm` | Not available |

- Resource field: count, vendor and optional model. Whole devices first; sharing one device between services later.
- Admins enable GPUs per backend and grant them to projects with a quota. The scheduler tracks the inventory per node.
- Utilisation and memory metrics per device.
- Templates for local model servers. `ai/openai` with API set to Chat Completions can point at one, so the assistant can run on the owner's own hardware.

### Static sites (P3b)

A resource type with no running container: the router serves files from content-addressed storage.

- **Source**: a repository with an optional build step (command and output directory, detected for Vite, Astro and similar), or a folder uploaded with `kild up --static ./dist`.
- The build step runs in the normal builder, with the build cache, tool caches and build-time variables.
- Deploys are atomic and rollback is instant, because a deployment is a pointer to a file set. PR previews cost almost nothing.
- Single-page-app fallback, clean URLs, `_redirects` and `_headers` files, long cache lifetimes for hashed assets, precompressed files, a custom 404 page.
- Proxy rules send chosen paths (for example `/api/*`) to another service in the environment.
- Domains, access policies, analytics and error pages work as for any service.

### Queues (`q/*`) and key-value stores (`kv/*`) (P3b)

Resource types that are added from the canvas and connected to a service or function by drawing an edge, which injects the endpoint and a scoped token (or a native binding in the isolate function tier).

The built-in stores keep their data in per-project files, **not** in Kild's system database, so application traffic can never slow the control plane. `q/nats`, `q/redis` and `kv/redis` are alternatives.

| | Queue | Key-value |
|---|---|---|
| Operations | Publish, pull, acknowledge; push delivery to a service URL or a function's queue handler | Get, put, delete, list by prefix, bulk, compare-and-set, counters, watch |
| Options | Delay, retries with backoff, dead-letter queue, visibility timeout, ordering key, deduplication id, batches, consumer concurrency and rate limits | Expiry per key, namespaces, value size limit |
| Access | HTTP API; TypeScript, Python and Go clients | HTTP API; the same clients |
| Dashboard | Browse, peek, requeue, purge; depth and age charts; alerts | Browse, edit, import and export |

Both: quotas, metrics, inclusion in environment backups, and an empty copy per PR environment.

### Durable workflows (P4b)

Multi-step jobs that survive restarts.

- Written in code with a small SDK (TypeScript, Python, Go). The engine calls the service or function over HTTP for each step and stores each step's result, so a retry resumes after the last finished step. This reuses the rule that every trigger is an HTTP request.
- Steps, retries with backoff, timers, waiting for an event, fan-out, compensation.
- Triggers: event, schedule, queue message, webhook, API.
- Dashboard: runs, a timeline per run, retry from the failed step, cancel, pause. Each step is a trace span.
- Concurrency and rate limits per workflow. A run stays on the deployment it started on.
- State lives in one file per environment (D380): the queue and key-value stores cannot store a result and plan the next step in one act.
- Until this ships, existing workflow engines are offered as templates.

## Ecosystem

### Template browser ("community hub") (P3b)

Deliberately simple, as the owner specified.

- One JSON index file bundled into the binary: an id and metadata per template (name, description, category, icon, tags).
- The templates themselves are bundled too, each stored under its id.
- The hub view is a searchable, filterable browser over that index. Choosing a template opens the normal "deploy template" flow.
- No accounts, ratings, publishing flow or remote service. New community templates arrive by pull request to the repository and ship with the next release.

### Generate a template from a project (P3b)

- Turns an environment into a template file (Compose plus `x-kild`).
- Secrets become generated values or inputs the installer is asked for. Image references keep their tag or are pinned to a digest, as chosen. References between services are kept.
- A preview shows the result before saving. Output: a file, or the workspace's private template list.

### Artifact builders for other forges (P3b)

`b/gl` (GitLab job artifacts) and `b/fj` (Forgejo and Gitea Actions artifacts), with the same contract and settings as `b/gh`. The code that turns an artifact into an image is one shared package.

### Terraform and Pulumi providers (P4b)

- A provider for Terraform and OpenTofu (`sdk/terraform`, D376): projects, environments, services, functions, cron jobs, static sites, databases, volumes, buckets, queues, KV stores, shared variables, domains, component instances, tokens. Its settings come from Kild's own schemas. Guide: `site/src/content/docs/guides/terraform.mdx`.
- Pulumi uses the provider's program directly, so only one provider is maintained.
