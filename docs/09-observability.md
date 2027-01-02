# Observability

## Pipeline

Everything is OpenTelemetry (OTLP) inside Kild.

```mermaid
flowchart LR
    cg[cgroup stats] --> p
    wl[workload logs] --> p
    bl[build logs] --> p
    al[access logs] --> p
    ot[app OTLP] --> p
    p["core pipeline<br/>(tag, redact, rate-limit)"] --> ts["telemetry store (o/*)"]
    p --> ex[any number of OTLP exporters]
```

| Source | How it is collected |
|---|---|
| CPU, memory, IO, out-of-memory kills | Read directly from cgroup v2 files by the agent. Network counters come from the workload's namespace. Utilisation (`cpu_percent`, `memory_percent`, D169) is written next to them: over the workload's limit, or over the backend host's size (its `Fingerprint`) when it has none |
| Volume usage | What the volume driver measures (D84), written as `volume_used`, `volume_size` and `volume_percent` every `telemetry.metrics.volume_interval` and whenever someone looks at the environment. Workloads' writable layers are not measured: no backend reports them cheaply |
| GPUs (D381) | With the stats of the service that has one: `gpu_percent`, `gpu_memory`, `gpu_memory_total` and `gpu_temperature`, a line for each card (label `gpu`). What a card does not say is left out, such as the memory of an Intel card |
| The host and Kild itself | Every `telemetry.metrics.platform_interval` (D169): the server's CPU, memory, disk and network from `/proc` and `statfs` (`host_*`, instance admins only), and Kild's own counts from its caches: running services by backend, builds, deployment states, live deployment numbers, sandboxes, snapshots, build cache sizes and `kild_info{version}` |
| Workload stdout and stderr | The backend's log stream. This is a mandatory part of the backend contract. What exited is read to its end before the deploy engine deletes it (D375), so a crash loop, a scheduled run and a pre-deploy command are in the log however short they ran |
| Build logs | The builder's structured step events |
| HTTP access logs | The router's fixed log schema: route, deployment, replica, status, bytes, durations, trace id, host (`domain`), path, query string (`@query`, credential values redacted) and the router that served it (`@ingress`: caddy, nginx, traefik, envoy) |
| Application telemetry | An OTLP receiver on each environment's private network. Every workload gets `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME` and resource attributes injected, so an instrumented app reports with no configuration |

The core tags every record with project, environment, service, replica and deployment, redacts known secret values, and applies a per-replica rate limit so one noisy app cannot fill the disk.

"OpenTelemetry export" is the fan-out: any number of OTLP exporters can be configured per instance, and per project by non-admins if the admin allows it. Log drains use the same mechanism.

## Telemetry store (`o/*`)

| Call | Purpose |
|---|---|
| `Ingest` | OTLP batches |
| `QueryMetrics` | Range query with a step; optionally reduced over a window (`over_time`, `window_ms`) and combined across series (`aggregate`, `by`) in the store |
| `LogStats` | Rolls matching log records up per step: count, sum, avg, min, max, quantile, count_distinct, first, last or a histogram of a field, grouped by labels or attributes. It generalises `CountLogs` |
| `SearchLogs`, `TailLogs` | Filter, time range, cursor; live tail as a stream |
| `GetTrace`, `SearchTraces` | By id; by service, duration, status, attributes |
| `Usage`, `Retention` | Disk used, oldest record |
| Capabilities | For example "no traces" |

The UI only ever calls these. Queries use a small Kild filter syntax that each component translates to its own query language:

```
service=api level=error @user_id=42 "connection refused"
@status>=500 @path=/api/* (service=api OR service=web) -"health check"
```

Terms are ANDed; `OR` (upper case) between terms, parentheses group and a leading `-` negates a term or group (mixing `AND` and `OR` at one level is refused: add parentheses). Values, words and keys go in double quotes when they hold spaces or brackets (`@"content type"=json`), where `\"` is a quote. `*` in a value is a wildcard (`\*` a literal star), `=~` and `!~` compare ignoring case, `> >= < <=` compare numbers (`level>=warn` compares severity), `key=*` needs a value and `key!=*` needs none. Calls also report the store's own query (`native`: LogsQL, MetricsQL) for query plans.

### Default: `o/victoria`

VictoriaMetrics, VictoriaLogs and VictoriaTraces single-node binaries, run as supervised child processes. All are Apache-2.0.

- Default retention (D18): metrics, logs and traces 90 days each, under an overall cap of 10% of the data disk. When over the cap, logs are dropped before metrics. All four numbers are admin settings.
- Logs and metrics ship in P1 so no throwaway store is ever built. Traces follow in P2.
- **Before this is locked in**, its idle memory must be measured on a 1 to 2 GB server. If it is too heavy, the fallback is a lighter built-in mode for small hosts.

Other stores (a Grafana stack, ClickHouse, GreptimeDB, a hosted vendor) are either an `o/*` component or simply an exporter.

## What users see

- **Log explorer**: one query box across build, deploy and HTTP logs. JSON lines become structured fields. Levels are coloured. Time range, live tail, "view in context", download, and a shareable link that preserves the query.
- **Metrics**: per service and per replica, with deploy markers on every chart. Request rate by status class, error share, latency percentiles and a latency heatmap from the router, all of them queries ("Queries" below), with the query explorer at the top of the page.
- **Sandbox metrics** (D117): sandboxes are collected like services (their workload labels map to the sandbox id); CPU, memory against the limit, network, disk I/O and processes, live on `env.<id>.metrics` and as history from `GET /v1/sandboxes/{id}/metrics`. The collector follows every container backend and network the kild agent lists (`agent:gvisor` included, D148), keeping the agent's last answer while it is down; a stream's first failure is a warning in the server log. On gVisor the processes count is the host threads of the sandbox's kernel (the Sentry).
- **Traces**: a waterfall view, searchable. Spans come from three places: isolate functions (always, D130), apps with OpenTelemetry, and the router, for services with request tracing on (`config.tracing`, or `router.tracing.enabled` for a project; off by default, D462). n/caddy continues the caller's trace and hands the app its own span as the parent; n/nginx, n/traefik and n/envoy record a span of their own that the app's spans do not join.
- **Server-Timing** (D168): answers carry how long each Kild hop took (`kild-front` for a tunnel's origin front, `kild-router` and `kild-upstream` from n/caddy, `kild-wake` from the activator, `kild-gw` and `kild-fn` from the function gateway), so the browser's DevTools and `curl -D -` tell Kild's time from the network's. Durations only, no names or addresses; `net.server_timing` turns it off per environment. A function's invocation `durationMs` is `kild-fn`; the router's access log `durationMs` is `kild-router`. n/cf adds the tunnel leg (cloudflared's QUIC round trip, packet loss, edge locations) to Settings › Networking › Publishing.
- **Dashboards**: per environment, built from the same queries. Panels of signal `query` take a telemetry query; `heatmap` and `histogram` panels show its distributions.
- **Tracing without code changes**: an optional per-service toggle that runs OpenTelemetry's eBPF instrumentation on the host. Off by default. It needs host privileges and does not work for gVisor or microVM workloads.

Live tail uses one shared subscription per filter on the server, fanned out to viewers, and every query is bounded. Unbounded history reads and a collector per browser tab are what caused out-of-memory crashes in comparable tools.

## Queries

Charts, panels and alerts over telemetry are written in one query language, **kQL** (D155, named in D392; not the KQL of Microsoft or Elastic); the user reference is the site's kQL page (`site/src/content/docs/reference/query-language.mdx`). It is a superset of Railway's RailQL (docs.railway.com/observability/railql) for the sources Kild has, so a Railway query pastes in and means the same, plus Kild's additions:

```
http rollup histogram(total_duration) by service | merge | p95
((http{http_status>=500} rollup count) / (http rollup count)) | to %
(http rollup count) / (http rollup count offset 1d)
metric cpu | sum as "CPU" ; metric memory | max as "Memory" & metric memory_limit | max as "Limit"
http rollup count | rate | compare 1d, 7d
```

- **Language** (`core/telemetry/ql`): `source{filter} rollup fn(field) by labels over window offset d | stage | stage`, with arithmetic between queries. Sources `http`, `logs`, `build_logs`, `traces`, `spans` and `metric <name>`; RailQL's field names (`total_duration`, `http_status_class`) and Kild's (`duration_ms`, `status`) both work. Kild adds `offset`, `| top N`, `| bottom N`, `| fill n`, `level>=warn`, bare words as message search, custom OTLP metrics and `@key` log fields. Not supported, each with `E_NOT_SUPPORTED` and what to use instead: the `dns` and `flows` sources, rollups over traces and spans (they list rows), and the http fields the router does not record (`request_id`, `upstream_*`, `response_details`, the protocols).
- **Several graphs** (D392, `core/telemetry/ql/graphs.go`): `;` puts graphs under each other, `&` (binds stronger) puts lines in one graph when their units are of one kind and otherwise makes two graphs with `W_DIFFERENT_UNITS`, `as "Name"` names a part, `| compare 1d, 7d` adds the same line from earlier. The parser finds the separators, so quotes, filters and comments never split. It is one layer above the single query: check every part, run them (`telemetry.query.parallel` at once) on one time grid within the limits of one query (sources, series, rows and time are shared; `telemetry.query.max_graphs`), and answer `graphs`, each holding what its query answers alone or its own errors. A query without the new symbols never enters that layer, so its answer stays byte for byte as it was. Where one number is needed (monitors, release checks, log metrics) `ql.One` refuses with `E_ONE_GRAPH`.
- **Checking**: parse, then type every node (counter, up-down, gauge, histogram, rows) with its unit and labels before anything runs. Each problem is a diagnostic with RailQL's code where it has one (`K_` and some `E_`/`W_` codes are Kild's), the byte range to underline, what, why, how to fix, and corrected queries to run in one click.
- **Planner**: every source becomes store calls with a Kild filter (the scope, the source's base terms and the query's own), so it runs on any `o/*` component. Event rollups go to `LogStats`, which `o/victoria` turns into one LogsQL `stats by (_time:step offset …, labels)` pipe; metrics go to `QueryMetrics`, whose `over_time`, `window_ms`, `aggregate` and `by` become MetricsQL. Rows go to `SearchLogs`, traces to `SearchTraces` and one trace's spans to `GetTrace`. Stages and arithmetic run in core on the returned series. The step aims at about `telemetry.query.points` (300) points, rounded to a whole 30 s, minutes, hours or days, never under `telemetry.query.min_step` (30 s) or, with metrics, `telemetry.query.metrics_min_step` (1 min); a window is widened to whole steps (`W_WINDOW_WIDENED`). A percentile or mean read straight from `rollup histogram(F)` is asked of the store per step, from every event. Every result carries its plan: the source used and why, and per call the store's own query, the filter, step, series and time.
- **Limits**, all settings: length, sources per query, series, rows, timeout (`telemetry.query.*`). Ranges before log retention are clamped (`W_RANGE_CLAMPED`) or refused (`E_RANGE_BEFORE_RETENTION`).
- **Request metrics** (`core/telemetry/requests.go`): the pipeline counts every router access line, before rate limiting, into per-interval (`telemetry.requests.interval`, 1 min) metrics in the metrics store: `kild_http_requests` by service, environment, status class and method, and `kild_http_duration_ms_bucket` by service, environment, status class and `vmrange` (bounds `telemetry.requests.buckets`). They are kept as long as metrics (90 days by default), which may be set longer than logs. An `http` rollup that is a `count` or `histogram(total_duration)`, grouped and filtered only on those labels (status ranges on whole hundreds count as classes), reads them when the range reaches past log retention, is longer than `telemetry.query.preaggregated_after` (72 h), or the caller asks (`source: preaggregated`); the plan says so and the result carries `K_PREAGGREGATED`, since percentiles are then estimated within buckets. `source: raw` forces access logs.
- **Explorer**: a query bar and chart at the top of the Metrics page (`ui.query.*`): problems underlined after a pause in typing, suggestion chips and saved queries, history, a heatmap with percentile lines over it, and live refresh that runs the query again about once per step, at most every `ui.query.live_min_interval`. Several graphs share the plot's left and right edge, the cursor and the zoom (drag; `from` and `to` in the address); each has its view (`viz=line,heatmap`) and a menu, the plus under them adds one, and `viz=indexed` draws all their lines in one graph from 100. The query runs by itself `ui.query.autorun_delay` (1 s) after typing stops when its check finds no error. The request charts on the Metrics page and each service's Metrics tab are the same queries.
- **Query bar** (D166, also the query field of monitors and dashboard panels): autocomplete that knows the place (fields of the source, operators of the field, values from the schema and from the last hour of data, stages that fit what flows into the pipe), fuzzy matching with the matched letters marked, the rest of the first suggestion in grey (Tab takes it; Enter runs unless the arrows chose one), calls typed with the caret between their parentheses, and the selected item's signature, description and example beside the list. It grows with the query to `ui.query.max_lines`, then scrolls; Shift+Enter breaks the line.
- **Spark button** (D166, Ctrl/Cmd+I): type what you want next to the bar ("p95 by service", "make it a heatmap") and the model's checked query replaces the bar's text, with what changed tinted, a one-line explanation and Undo. It is one request to `POST /v1/projects/{id}/telemetry/query/write` with the current query and view as context: no chat opens and nothing is stored. It needs the assistant and a model provider, and says where to set them up when they are missing (`assistant.query.*`).
- **Monitors and panels**: a monitor of kind `query` runs its query over the window as one point per series and compares it with the threshold; dashboard panels of signal `query` chart it, `heatmap` and `histogram` panels show histogram rollups. A panel's height is shared by the graphs of its query, and `views` gives each its own kind.
- **API and assistant**: `POST /v1/projects/{id}/telemetry/query` runs a query (422 `invalid_query` with the diagnostics when it cannot), `POST …/telemetry/query/validate` checks one, `GET /v1/telemetry/query/schema` describes the language. `POST …/telemetry/query/write` asks the model once for a query from plain words and the current query (the spark button). For a live chart a client runs the query again about once per step. The assistant has the three as read-only tools and shows queries in ```` ```kql ```` blocks (```` ```railql ```` still works) with Open in explorer and Add to dashboard buttons; it does not edit dashboards itself, because dashboard writes are not staged changes.

## Line markers

A log line can start with a marker that sets how the log view draws it (D85). The tag is taken out of the text: search, filters, copy, share and download never see it. Apps can print them too (`logs.markers.scope`).

| Marker | Draws |
|---|---|
| `[kild:blue]` `red` `green` `yellow` `purple` `orange` `cyan` `pink` `gray` | The line in that colour |
| `[kild:step]` | Purple, with a spinner and a stopwatch at the end until the next line; the stopwatch then keeps the step's time and the line turns gray. Only the newest step of a running deployment is purple |
| `[kild:estimated_wait:30]` | A countdown from 30 s at the end; past 0 a spinner until the next line, which hides it |
| `[kild:healthcheck:300]`, `[kild:healthcheck:240/300]` | Yellow, with a bar of the time left (300 s, or 240 s left of 300 s) until the next line |
| `[kild:killed]` | Dark red, with a skull at the start |
| `[kild:done]` | Green, with a check mark at the start; ends every step, wait and health check of the deployment that still runs, whatever its stream |
| `[kild:ci]` | Blue; an external CI run as `label · state · pipeline url · job url`, shown on the deployment page as a card (D300) |

Rules: the tag must be the very first thing on the line (no spaces or colour codes before it); one space after it is dropped; seconds are whole or decimal numbers; an unknown or malformed tag stays as text. "Next line" means the next line of the same stream (stdout, stderr, system, build) and deployment. Durations come from line timestamps, so old logs show each step's final time.

The API sends the marker in `marker` (no brackets) and the text without it; the raw line is `[kild:<marker>] <text>`. `kild logs` colours marked lines and `--json` passes `marker` through.

Kild marks its own lines: build steps (builder phases, BuildKit steps) and deploy steps (pull, start, restart, stop, wake) as `step`, a failed build step `red`, the last line of a build that worked `done` ("Build succeeded in 1m12s"; also for the code of a function and the files of a static site), health waits `healthcheck`, crashes, OOM kills and timed-out tasks `killed`, the restart backoff `estimated_wait`, and the state of a GitLab CI or Forgejo Actions run `ci`.

## Alerts and notifications

Core, behind an internal interface.

- **Channels**: email, Discord, Slack, ntfy, generic webhook. Chosen per event type, per project.
- **Events**: deploy failed, crashed, crash loop, out of memory, healthcheck failing, certificate renewal failing, backup failed, component degraded, disk filling up, a new Kild version.
- **Monitors**: thresholds on CPU, memory, disk and egress, on log queries, and (kind `query`) on any telemetry query that gives numbers.
- **The host itself** is monitored as a built-in system service: disk, load, memory pressure, Kild's own processes.

## Audit log and activity feed

Separate from telemetry. The audit log is an append-only table in the system database: actor, token id, address, action, resource, and a before-and-after diff with secrets stripped. It is visible to admins and exportable. The activity feed is the user-facing view of the same events, where each entry links to its diff.

## Hazards

- Never use request paths or user ids as metric labels.
- Disk caps are enforced before the disk is full.
- Live streams use server-sent events with heartbeats, which pass through every proxy including Cloudflare Tunnel.
- Clocks differ between nodes once there are several.
