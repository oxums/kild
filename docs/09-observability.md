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
| CPU, memory, IO, out-of-memory kills | Read directly from cgroup v2 files by the agent. Network counters come from the workload's namespace |
| Workload stdout and stderr | The backend's log stream. This is a mandatory part of the backend contract |
| Build logs | The builder's structured step events |
| HTTP access logs | The router's fixed log schema: route, deployment, replica, status, bytes, durations, trace id |
| Application telemetry | An OTLP receiver on each environment's private network. Every workload gets `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME` and resource attributes injected, so an instrumented app reports with no configuration |

The core tags every record with project, environment, service, replica and deployment, redacts known secret values, and applies a per-replica rate limit so one noisy app cannot fill the disk.

"OpenTelemetry export" is the fan-out: any number of OTLP exporters can be configured per instance, and per project by non-admins if the admin allows it. Log drains use the same mechanism.

## Telemetry store (`o/*`)

| Call | Purpose |
|---|---|
| `Ingest` | OTLP batches |
| `QueryMetrics` | Range query with a step |
| `SearchLogs`, `TailLogs` | Filter, time range, cursor; live tail as a stream |
| `GetTrace`, `SearchTraces` | By id; by service, duration, status, attributes |
| `Usage`, `Retention` | Disk used, oldest record |
| Capabilities | For example "no traces" |

The UI only ever calls these. Queries use a small Kild filter syntax that each component translates to its own query language:

```
service=api level=error @user_id=42 "connection refused"
```

### Default: `o/victoria`

VictoriaMetrics, VictoriaLogs and VictoriaTraces single-node binaries, run as supervised child processes. All are Apache-2.0.

- Default retention (D18): metrics 30 days, logs 7 days, traces 3 days, under an overall cap of 10% of the data disk. When over the cap, logs are dropped before metrics. All four numbers are admin settings.
- Logs and metrics ship in P1 so no throwaway store is ever built. Traces follow in P2.
- **Before this is locked in**, its idle memory must be measured on a 1 to 2 GB server. If it is too heavy, the fallback is a lighter built-in mode for small hosts.

Other stores (a Grafana stack, ClickHouse, GreptimeDB, a hosted vendor) are either an `o/*` component or simply an exporter.

## What users see

- **Log explorer**: one query box across build, deploy and HTTP logs. JSON lines become structured fields. Levels are coloured. Time range, live tail, "view in context", download, and a shareable link that preserves the query.
- **Metrics**: per service and per replica, with deploy markers on every chart. Request count, error rate and latency from the router.
- **Sandbox metrics** (D117): sandboxes are collected like services (their workload labels map to the sandbox id); CPU, memory against the limit, network, disk I/O and processes, live on `env.<id>.metrics` and as history from `GET /v1/sandboxes/{id}/metrics`. The collector follows every container backend and network the kild agent lists (`agent:gvisor` included, D148), keeping the agent's last answer while it is down; a stream's first failure is a warning in the server log. On gVisor the processes count is the host threads of the sandbox's kernel (the Sentry).
- **Traces**: a waterfall view, searchable. The router starts a span for every request and returns the trace id in a response header.
- **Dashboards**: per environment, built from the same queries.
- **Tracing without code changes**: an optional per-service toggle that runs OpenTelemetry's eBPF instrumentation on the host. Off by default. It needs host privileges and does not work for gVisor or microVM workloads.

Live tail uses one shared subscription per filter on the server, fanned out to viewers, and every query is bounded. Unbounded history reads and a collector per browser tab are what caused out-of-memory crashes in comparable tools.

## Line markers

A log line can start with a marker that sets how the log view draws it (D85). The tag is taken out of the text: search, filters, copy, share and download never see it. Apps can print them too (`logs.markers.scope`).

| Marker | Draws |
|---|---|
| `[kild:blue]` `red` `green` `yellow` `purple` `orange` `cyan` `pink` `gray` | The line in that colour |
| `[kild:step]` | Purple, with a spinner and a stopwatch at the end until the next line; the stopwatch then keeps the step's time and the line turns gray. Only the newest step of a running deployment is purple |
| `[kild:estimated_wait:30]` | A countdown from 30 s at the end; past 0 a spinner until the next line, which hides it |
| `[kild:healthcheck:300]`, `[kild:healthcheck:240/300]` | Yellow, with a bar of the time left (300 s, or 240 s left of 300 s) until the next line |
| `[kild:killed]` | Dark red, with a skull at the start |

Rules: the tag must be the very first thing on the line (no spaces or colour codes before it); one space after it is dropped; seconds are whole or decimal numbers; an unknown or malformed tag stays as text. "Next line" means the next line of the same stream (stdout, stderr, system, build) and deployment. Durations come from line timestamps, so old logs show each step's final time.

The API sends the marker in `marker` (no brackets) and the text without it; the raw line is `[kild:<marker>] <text>`. `kild logs` colours marked lines and `--json` passes `marker` through.

Kild marks its own lines: build steps (builder phases, BuildKit steps) and deploy steps (pull, start, restart, stop, wake) as `step`, a failed build step `red`, health waits `healthcheck`, crashes, OOM kills and timed-out tasks `killed`, and the restart backoff `estimated_wait`.

## Alerts and notifications

Core, behind an internal interface.

- **Channels**: email, Discord, Slack, ntfy, generic webhook. Chosen per event type, per project.
- **Events**: deploy failed, crashed, crash loop, out of memory, healthcheck failing, certificate renewal failing, backup failed, component degraded, disk filling up, a new Kild version.
- **Monitors**: thresholds on CPU, memory, disk and egress, and on log queries.
- **The host itself** is monitored as a built-in system service: disk, load, memory pressure, Kild's own processes.

## Audit log and activity feed

Separate from telemetry. The audit log is an append-only table in the system database: actor, token id, address, action, resource, and a before-and-after diff with secrets stripped. It is visible to admins and exportable. The activity feed is the user-facing view of the same events, where each entry links to its diff.

## Hazards

- Never use request paths or user ids as metric labels.
- Disk caps are enforced before the disk is full.
- Live streams use server-sent events with heartbeats, which pass through every proxy including Cloudflare Tunnel.
- Clocks differ between nodes once there are several.
