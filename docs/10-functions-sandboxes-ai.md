# Functions, sandboxes and AI

## Function runners (`f/*`)

### Two tiers, one trigger contract

HTTP is the base layer. Every trigger (an HTTP request, a schedule, a queue message) reaches a function as an HTTP request, so triggers never depend on the runtime.

| Tier | What it is | Handler shape | Cold start |
|---|---|---|---|
| **Isolate** | Many functions inside one long-lived runtime process | Workers-style: `export default { fetch, scheduled, queue }` with platform resources passed in | Milliseconds |
| **Process** | An automatically built container with scale-to-zero | An HTTP server on `$PORT`. Schedule and queue triggers arrive as a POST in CloudEvents form; a small shim turns that into a handler call | Seconds |

Each runner implements `Deploy(bundle, manifest)`, `Invoke(request)` and `Capabilities()`: runtime versions, supported triggers, limits, concurrency model and isolation level. Kild validates a function against these before deploying.

### Components

| Component | Tier | Notes | Phase |
|---|---|---|---|
| `f/oci` | Process | Runs a function from an image on the chosen container backend | P3 |
| `f/source` | Process | A shim per language plus an automatic build, then run by `f/oci` | P3 |
| `f/workerd` | Isolate | Workers-compatible runtime. Both isolate runners ship together (D13) and share the adapter and the TypeScript bootstrap | P3 |
| `f/deno` | Isolate | Better Node and npm compatibility, permission flags per function | P3 |
| `f/wasm` | Isolate | WASI HTTP components (0.2 and 0.3) in a Rust runner embedding Wasmtime, one runner per node, a fresh instance per request. See [WASM functions](#wasm-functions-fwasm-p4-d123) (D123) | P4 |
| `f/quickjs` | Isolate | Last, if ever: weak Node compatibility and recurring security fixes | Not scheduled |

The brief's other names are **presets of `f/source`**, each a shim and a base image:

| Preset | Phase |
|---|---|
| `f/node`, `f/bun`, `f/python` | P3 |
| `f/go`, `f/rust`, `f/php`, `f/ruby`, `f/jvm`, `f/dotnet` | P4 |

The brief said "start with Node.js, Python and OCI" but listed no Node runner; `f/node` is added as a preset. Adding a language is a shim and a base image, not a new component.

### Details

- **Dependencies**: inline imports with a pinned version, resolved to a lockfile at deploy time, with the resolved bundle stored so a deployment never depends on a package registry being up. Python uses inline script metadata.
- **Isolation**: isolates are not a security boundary. Each project gets its own runtime process, and the admin can require that process to run inside `c/gvisor` or `c/microvm`. `f/wasm` is the exception: one runner per node for every project, so its own defence in depth applies (D123).
- **Resources**: buckets, queues and databases are bound to a function by name. They appear as bindings in the isolate tier and as environment variables in the process tier.
- **Limits**: timeout, memory and concurrency per function. An optional warm minimum of one instance.
- **Tracing**: the trace context is passed through every trigger.
- **Editor**: CodeMirror in the dashboard, save to deploy, version history with rollback. Multiple files are allowed.

### Triggers, cron and queues

Core services, not part of any runner.

- **Scheduler**: fires cron jobs and scheduled functions. One leader fires; a run is skipped if the previous one is still going; the missed-run policy is configurable. Cron jobs for ordinary services use the same scheduler.
- **Queue**: starts as a table-backed queue in the system database, behind an interface. Delivery is at least once, with visibility timeouts and a dead-letter queue. From P3b, queues that apps and functions use are `q/*` queue resources with their own storage (see [17-adopted-features.md](17-adopted-features.md)), and function queue triggers move onto them. The table-backed queue stays for Kild's own internal work.

### As built in P3 (D93 to D96)

- **Create**: the canvas Add picker's Function entry (name, runner, language or image, public), or `POST /v1/environments/{id}/functions`. It starts from a starter that answers HTTP, a schedule and a queue, and deploys at once.
- **Edit**: the function's Code tab: files, the CodeMirror editor, the runner's check as you type, Deploy (⌘S), then Test (HTTP, a schedule firing, a queue batch; Copy as curl), Invocations (live, replay in Test), Logs, and Triggers & limits. API: `GET/PUT /v1/functions/{id}`, `POST /v1/functions/{id}/check`, `POST /v1/functions/{id}/test`, `GET /v1/functions/{id}/invocations`, `GET /v1/functions/{id}/runner-logs`, `GET /v1/function-runners`.
- **Source** (D121): Settings → Source picks where the code comes from. **Manual** (the default): the Code tab's files. **Git file**: a file or folder of a repository (repository, branch, path, entry). **Build output**: the repository is built by a builder (`b/*`: auto, Dockerfile, buildpacks, Nixpacks; root directory for monorepos) and a file or folder of the result is the code (e.g. `dist/worker.js`, relative to the image's working directory, or absolute). Git and build sources fetch at every deploy, and a push to the branch redeploys the function as for a service (webhooks or polling, skip markers, auto-deploy switch; a git source redeploys only when the push changes its path). Each deployment writes the files it fetched into its snapshot (`spec.function.files`, `entry` and `origin`: repository, branch, commit, path, image, time), so rollbacks, a runner that lost the function and the Code tab use exactly that code; the Code tab shows it read-only ("from `<repo>@<sha>: <path>`") with Edit a copy (back to Manual with these files), Fetch again (`POST /v1/resources/{id}/redeploy`) and Source settings. Private repositories and uploads work through the source providers, as for services; `sources.github.share` gates the repository like a service's. Isolate runners only (`f/deno`, `f/workerd`): `f/source` builds a container from the function's own files. Limits: `functions.files.max_bytes` (the files together), `functions.source.max_files`, `functions.source.read_timeout`; `functions.source.entry_names` picks the entry when none is set. API: `spec.source` on `PUT /v1/functions/{id}` and `POST /v1/environments/{id}/functions`; `code` on `GET /v1/functions/{id}` is what runs.
- **Binary files** (D121): a file may be binary (`encoding: "base64"`, its bytes in base64), such as a `.wasm` module; fetched folders keep them. Importing one gives a `WebAssembly.Module` for `.wasm` and an `ArrayBuffer` for anything else, on f/workerd (wasm and data modules in `config.capnp`) and f/deno (read next to the bundle, with `--allow-read` of just those files). The entry is text; `functions.files.max_bytes` counts the decoded bytes. The Code tab shows a binary file's size and Download instead of the editor, and uploads files in Manual mode (the Upload button, a drop on the code, or Replace).
- **Open in VS Code** (D122): the Code tab's VS Code button, Open in VS Code in the canvas menu or the palette open `/editor/functions/{id}`: VS Code for the Web on the function's files, with a Kild sidebar of native views: Changes (changed files → diff; Deploy, Review, Discard), Test and Ask agent (webviews), Invocations (Replay, Copy as curl, Open logs) and the development copy's Logs, plus a Deploy status-bar item. Files live in a per-user **working copy** on the server (`GET/PUT/DELETE /v1/functions/{id}/workcopy`, `baseVersion` → 409 `workcopy_changed`, live `function.workcopy` events), so a save in VS Code reaches the Code tab at once and the other way round (`ui.functions.workcopy.sync_delay`). Deploy sends the working copy to `PUT /v1/functions/{id}` and clears it. Test (`POST …/workcopy/test`) runs the working copy, not the deployed code, as a development copy `<id>-dev`: on an isolate runner beside the deployed one; on a process runner (f/source, f/oci) as a temporary deployment built and started like the function (`POST/GET/DELETE …/workcopy/dev`, build log in the Test view, Cancel). It is removed `functions.editor.dev_idle` after its last test, and a build still running after `functions.editor.dev_start_timeout` is cancelled; `GET …/workcopy/logs` is its log. Triggers and limits are the file `.kild/function.json` (http, schedules, queues, limits, permissions), checked against a JSON schema as you type and deployed with the code. Ask agent (`POST …/workcopy/agent`) lets the assistant change only the working copy, then shows a diff with Undo. VS Code itself is downloaded on first use from a pinned, checksummed build (`functions.editor.vscode.url`, `.integrity` or the `.sri` next to the archive; Kild's own builds of microsoft/vscode tags come from `.github/workflows/vscode-web.yml`; `file://` for offline installs; status and retry at `GET /v1/function-editor`, `POST /v1/function-editor/prepare`); the extension source is `extensions/kild-functions` (`just vscode-ext` rebuilds `core/fneditor/ext`). Off per scope with `functions.editor.enabled`; extensions install from Open VSX (`functions.editor.extensions_gallery`, empty turns it off; each user is told once that extensions run as them). Webviews (Test, Ask agent, Markdown preview, extension pages) load from `<hash>.<host>` served by Kild when the page is HTTPS or localhost and that address answers (nothing to set on localhost; a wildcard DNS record and certificate on a domain, or `functions.editor.webview_origin`), and otherwise from Kild's own address (`/editor/webview/<key>`, D144): plain HTTP, tunnels, IP addresses. Such views run with the user's Kild session (`functions.editor.webview_same_origin` chooses whose may), and on plain HTTP they can't show the function's own files (that needs a service worker); each browser is told once. `?file=` opens that file first. A function whose source is Git or a build does not open there: the page says so (edit the repository, or set the source back to Manual).
- **Call**: `/v1/functions/{id}/invoke/<path>` with a token that may deploy it; `/fn/{id}/<path>` without auth when it is public.
- **WebSockets** (D129): isolate functions accept them as their runtime does (`Deno.upgradeWebSocket(req)` on f/deno; `new WebSocketPair()` and `new Response(null, { status: 101, webSocket: client })` on f/workerd) at their domains, `/fn/` and the invoke path. The runner's `Socket` RPC (a bidirectional stream) carries whole messages between Kild and the runtime; Kild accepts the client only once the function did, and otherwise returns what the function answered. Limits: `functions.websocket.idle_timeout`, `max_duration`, `max_message_bytes`; a redeploy closes old sessions with 1012 after `functions.websocket.drain_grace`. One session is one invocation (status 101, messages, bytes, close code). The Test tab's WebSocket mode (path, headers, subprotocols; text, JSON, base64 or hex messages; a live transcript; Copy as websocat or JavaScript) goes through `GET /v1/functions/{id}/test-socket`, an authenticated JSON bridge, because a browser WebSocket can't send headers or report why a handshake failed.
- **Tracing and logs** (D130): isolate functions are traced with no import. A global `kild` (`trace`, `span`, `log.debug/info/warn/error`, `metric`, `traceId`, `enabled`; types in `.kild/kild.d.ts`) comes from the bootstrap's prelude (`plugins/function/internal/isolate/telemetry.ts`). Kild's core emits an invocation span per call (continuing an incoming `traceparent`; `Invocation.traceId`/`spanId`) and passes the trace on. f/deno uses Deno's built-in OpenTelemetry (`OTEL_DENO`, console export off) and `Deno.telemetry`; f/workerd's prelude keeps spans in AsyncLocalStorage (`nodejs_als`) and posts OTLP/HTTP JSON through a `KILD_OTLP` external service bound to the receiver only. Console and `kild.log` lines carry a tag (`\x1e{l,t,s,a}\x1f`) the runner strips into `LogLine.level/trace_id/span_id/attrs`, so the log buffer links them to traces. Settings `functions.telemetry.{enabled,traces,logs,metrics,sample_ratio}`, overridable per function (`spec.telemetry`, Triggers & limits → Telemetry); sampling is TraceIdRatioBased on the trace id, enforced by the receiver through the `kild.sample_ratio` resource attribute (Deno ignores `OTEL_TRACES_SAMPLER`). Guide: `site/src/content/docs/guides/function-tracing.mdx`.
- **Starter files**: a new Manual function gets `index.ts` (fetch, scheduled and queue, using `kild.log`, `kild.trace` and `kild.metric`), `README.md` (get-started docs for its tier, from `core/functions/starter/README.md`; runners load `.md` as text, so it is never an asset and only bundled if code imports it) and, on the isolate tier, `.kild/kild.d.ts` (read-only in VS Code, beside the virtual `.kild/function.json`).
- **Domains** (D125): a function's Settings → Networking takes generated, custom and tunnel domains like a service's. A process-tier function is routed like a service (its PORT). An isolate function (f/deno, f/workerd) has no port: all its domains share one route `<id>:fn` to the **function gateway**, a loopback listener in the core (`functions.gateway.bind`, `functions.gateway.read_header_timeout`; the `core/activator` pattern, so it works behind every router), with the router setting `X-Kild-Function: <env>/<id>` over anything a client sent. The gateway runs the function only when the request's host (Host, else X-Forwarded-Host; port and case ignored, `*.` wildcards one label deep) is one of the serving deployment's domains, else 404 with what to do; a function nothing serves answers 503. The domain is the function's own origin: cookies and Set-Cookie pass, no CSP sandbox (unlike `/fn/`). Adding a domain publishes the function even when `http.public` is off. Requests go through the buffered Invoke path (`functions.invoke.timeout`, `functions.http.max_body`): no streaming and no WebSockets until the streaming path (D123) lands. Router rules can target a function (D126), e.g. `/api/*` on a service's domain: the rule's target sets the function's `X-Kild-Function` (routers replace a client's value; template routers through the decision service, which removes it from every other request), and the gateway also accepts the hosts of routes whose rules send requests to that function.
- **Handler** (isolate tier, and the Node/Bun shims), Workers-style: `export default { fetch(req, env, ctx), scheduled(event, env, ctx), queue(batch, env, ctx) }`; Python: the same names as functions in the entry file (`from kild import Response`). In a queue handler `message.retry()` or `batch.retryAll()` retries messages; throwing retries the whole batch.
- **Settings**: `functions.*` (timeouts, body size, invocation retention, schedule time zone, batch size), `queue.*` (visibility, retries, sizes), the runners' own component settings (binary paths, versions, images), and `ui.functions.*` for the editor.
- **Not built yet**: a private hostname for isolate functions (`<name>.internal` is a network alias, and an isolate has no network attachment, so `KILD_PRIVATE_DOMAIN` is not set for them and Settings says to call the public domain or `/v1/functions/{id}/invoke/`; D125), resolving `npm:`/`jsr:` imports to a lockfile at deploy time (local files are bundled; package imports are left to the runtime), a warm minimum, bindings of buckets and databases by name (variables are passed as the env), project-wide runtime processes, running isolate runtimes inside `c/gvisor`.

### WASM functions (`f/wasm`, P4, D123)

A function can be a WebAssembly component. `f/wasm` is a runner choice in the usual Function flow (Add picker, Settings → Runner), so creating, testing, invocations, logs, triggers, sources and rollbacks work as for the other runners.

**Runtime**

| Topic | Plan |
|---|---|
| Engine | Wasmtime, pinned to an LTS release (`functions.wasm.wasmtime`; 48.x when written). Patches ship within days of a Wasmtime advisory |
| Host | `f-wasm`, a Rust process speaking `function.v1`. Rust because Wasmtime's component API is Rust-only and cgo is banned from the core |
| Processes | One runner per node, hosting every project's functions |
| Compiler | Cranelift only, Spectre mitigations on. The runner compiles each component once and caches the result by (digest, Wasmtime version, engine config, CPU features) |
| WASI | 0.2 (`proxy` world) and 0.3 (`service` world, native async) |
| Instances | A fresh instance per request (pooling allocator, copy-on-write heaps, `InstancePre`; microseconds). A function may opt in to reusing a warm instance (`limits.reuse`, kept for `functions.wasm.reuse.idle`) |
| CPU | Epoch interruption enforces the timeout (`functions.wasm.epoch_tick`, 10 ms). Fuel is an optional per-function budget (`limits.fuel`), deterministic and reported per invocation; fuel-metered functions use a second engine in the runner |
| Precompiled code | Refused. `functions.wasm.allow_precompiled` (dangerous, off) accepts `.cwasm`; the runner never loads native code it did not compile itself otherwise |

**Defence in depth.** Every project's functions share one process per node, so Wasmtime is the only wall between tenants. The runner therefore runs unprivileged under seccomp and Landlock (its state directory, its socket and the egress path, nothing else). The admin can wrap it in `c/gvisor` (`functions.wasm.gvisor`: off, auto, on), which protects the host, not one tenant from another. Kild suggests gVisor on arm64 hosts, where Wasmtime is tier 2 and had three critical sandbox escapes in 2026. **Accepted risk** (the owner, D123): Wasmtime is the only boundary between projects on a node. One runner per node stays for density, and the risk is mitigated by shipping Wasmtime patches fast and by the gVisor option for the host.

**What a function exports**

- The `wasi:http` incoming handler. HTTP calls reach it, and so do schedules and queue batches as today's POST with CloudEvents headers and the trigger token (D93).
- Optionally the Kild world `kild:function`, which adds typed `scheduled(event)` and `queue(batch)` exports with per-message ack and retry. A component that exports them gets its schedules and batches there instead. The WIT package ships with the starters.

**What a function can reach**

| Need | How |
|---|---|
| Variables and secrets | Environment variables through `wasi:cli/environment`, and the same values through `wasi:config` |
| Outbound HTTP | `wasi:http` outgoing requests only, no sockets. The runner makes each request itself: it checks it against the project's egress policy (D89, with `permissions.net` as a ceiling, D96) after resolving the name, and sends it through `e/gateway` when the policy says so |
| Kild services (KV, buckets, queues) | No host bindings. The function calls Kild's HTTP API with a scoped, short-lived token minted per function (`functions.wasm.token.ttl`), read from `wasi:config` (`kild.token`, always current) or `KILD_TOKEN`. Its scopes come from the resources connected to the function on the canvas. The API address (`kild.api`) is reachable whatever the egress policy |
| Databases | The same way, through a SQL-over-HTTP endpoint of Kild's API scoped by that token (W3; it needs a security review before it ships). No sockets and no host SQL |
| Logs | stdout and stderr go to the runner's log ring and the resource's logs, as for the other runners |
| Metrics | Per invocation: duration, peak memory, fuel when metered, outbound requests and bytes |

**Streaming.** `function.v1` gains a streaming path. The runner declares `Capabilities.http_stream` and serves HTTP on a unix socket. The router proxies `/fn/…` and `/v1/functions/{id}/invoke/…` to it unbuffered, with signed invocation headers, so bodies stream both ways (SSE, uploads). Buffered `Invoke` stays for Test, schedules and queues.

**Code and builds**

- **Languages at launch**: Rust (`wasm32-wasip2`), Go (TinyGo or componentize-go), JavaScript and TypeScript (ComponentizeJS), Python (componentize-py). Each has a starter that answers HTTP, a schedule and a queue.
- **Sources**: upload a `.wasm`, an OCI reference, a Git file or Build output (D121, with binary files as `encoding: base64`), or the dashboard editor (Code tab or VS Code, D122), which compiles on the server.
- **Builds**: one inline Dockerfile preset per language on the existing builders, writing `/kild-function/app.wasm`. The editor's compile is the same preset build with the working copy as its context, so user build scripts never run on the host.
- **Toolchains** are not bundled. Each language's toolchain (the preset's pinned builder image) is downloaded on demand from a button, shown and checked like a component requirement (D114), with progress and errors that say what, why and the fix.
- **Artifacts**: the component is an OCI artifact in Kild's registry (one `application/wasm` layer); the deployment's snapshot holds its digest.
- **Code tab**: a read-only panel of the component's WIT imports and exports. A component that imports something the runner does not provide is refused before deploy, naming the import and the fix.

**Limits.** Every limit is a runner setting, and a function may set a lower one.

| Setting | Default | Notes |
|---|---|---|
| `memoryBytes` | 128 MiB | Per instance |
| Timeout | 30 s | `functions.invoke.timeout`. A function may opt in to a longer one, up to `maxTimeoutMs` |
| `maxTimeoutMs` | 30 minutes | The most a function may set. The global cap `functions.invoke.max_timeout` moves from 15 to 30 minutes to match |
| `poolSlots` | 1000 | Instances at once per runner. Each slot reserves address space, not memory |
| `maxMemoryTotal` | Half the node's memory | Instance memory the runner admits before callers wait |
| `queueWait` | 10 s | How long a caller waits for a free slot before a 503 that names the setting |
| `maxArtifactBytes` | 50 MiB | A Python component is about 17 MB |
| `defaultConcurrency` | 64 | Calls at once per function |

A function opted in to a 30-minute timeout can hold a pool slot for 30 minutes. The pool is sized for concurrent calls, not for requests per second, and a full pool queues callers with back-pressure. Epoch deadlines are counted in ticks, so long timeouts cost nothing extra. A queue handler that runs longer than its queue's visibility timeout (`queue.default.visibility_timeout`, 30 s) has its batch delivered again while it runs. Give such a queue a longer visibility timeout, or have the runner extend it while the batch runs.

**Later**: importing Spin apps (`spin.toml`) in the last phase. The phases are in [15-roadmap.md](15-roadmap.md).

## Sandboxes

A sandbox is a resource type that runs on any backend, not a backend itself. Backends declare what they can do: `fs_snapshot`, `mem_snapshot`, `pause`, `fork`.

### API

| Operation | Notes |
|---|---|
| `create` | From an image, a template or a snapshot; CPU, memory, idle timeout, network mode `isolated` or `private` |
| `exec` | Streaming output, stdin, a terminal, detached sessions, per-command timeout. Returns the exit code |
| `files` | Read, write, list, stat, mkdir, rename, remove, streamed transfer |
| `expose(port)` | Returns a URL |
| `snapshot`, `create from snapshot` | Filesystem first |
| `pause`, `resume` | With memory, where the backend supports it |
| `fork` | Later |
| `set_timeout`, `destroy`, `list` | |

Available over the HTTP API, the CLI, generated TypeScript and Python clients, and MCP tools.

This is Kild's own API (D21). Its operations and their semantics are kept close to the E2B SDK's, so an E2B-compatible endpoint can be added later as a thin translation layer without changing the sandbox model.

As built (P3, D90): `core/sandbox` keeps sandboxes as environment records and runs them on c/gvisor (`sandbox.backend`, else the first enabled c/gvisor, else the agent's, else c/fake in dev). HTTP: `/v1/environments/{id}/sandboxes` (list, create, `?wait=false` answers at once), `/v1/sandboxes/{id}` (get, delete, `pause`, `resume`, `timeout`, `exec`, `exec/stream` NDJSON, `terminal` WebSocket, `snapshots`), `/v1/environments/{id}/sandbox-snapshots` and `/v1/sandbox-snapshots/{id}`; files through the file browser API with the sandbox id. Pause is a checkpoint that stops the sandbox; resume restores it; a snapshot is a checkpoint that leaves it running, and creating with `snapshot` restores it into a new sandbox. Network modes: `isolated` (default `sandbox.network`) has internet under the project's egress policy and nothing else, `private` also joins the environment's network, `none` is loopback only. Limits and lifetimes are `sandbox.*` settings (CPU, memory, count per environment, `timeout`, `timeout_max`, `timeout_action` pause or delete, `paused_retention`). The timeout is a base (`sandbox.timeout`, 20 minutes, refilled by `keep_alive`, commands and the last terminal leaving) plus added time (`timeout/add`, up to `sandbox.extra_max`, used first); it stands still while a terminal or SSH session is attached or the sandbox is held (`hold`, ended by `sandbox.hold_idle` without requests) (D151). Live changes are `sandbox.updated` and `sandbox.deleted` (and `sandbox.snapshot.*`) on `env.<id>`. A starting sandbox carries its image pull (`pull`, live as ephemeral `sandbox.pull`), and a started one how long it took without the pull (`bootMs`, `pullMs`; D150). Generated TypeScript and Python clients are in `sdk/clients` (`just gen-sdk`). The Sandboxes tab lists them with time left, and opens each as a terminal, a Run view or its details.

Metrics (D117): the collector reports sandboxes like services. Live CPU, memory, network, disk I/O and processes ride `env.<id>.metrics` (the sandbox id as `resource_id`); `GET /v1/sandboxes/{id}/metrics?range=` is the history, read from the store also after a server restart (a paused sandbox keeps its chart); with none, its `reason` says why by the sandbox's state and quotes the commands to check its backend (D148). On gVisor the processes count is the host threads of the sandbox's kernel (the Sentry), not the processes inside, and the UI labels it so. The tab's Metrics view shows live readouts and the service charts. Shells (D116): the terminal runs the image's login shell (`sandbox.shell` overrides it; the badge in the terminal says which); `exec` keeps `/bin/sh -c`. SSH (D118): `ssh <sandbox-id>@<host> -p 2222`.

Ports on a domain (D119): `POST /v1/sandboxes/{id}/ports` `{"port":3000}` answers `https://3000-<sandbox>.<ui.forms.domains.base>` once the router serves it, with no deploy (E2B's `getHost`). Private by default: send `X-Kild-Access-Token: <token>` (from `GET /v1/sandboxes/{id}/ports`), or open `openUrl` in a browser once (it sets a cookie). `public: true` opens it to anyone; `domain` adds a custom domain (CNAME it to the generated host). While the sandbox is paused the route stays with no endpoints and the router answers the Offline page (D126); resuming brings it back. `via` publishes the port through the router, an `n/cf` with a wildcard (Cloudflare Tunnel) or an `n/ts` (a Tailscale Service); default `net.publish.sandbox_ports`, a project or environment setting, else `net.publish.via` (docs/06 "Publishing"). The Ports tab lists them with copy and open, suggests ports that listen inside (`GET …/ports/listening`) and warns about apps bound to 127.0.0.1. Settings: `sandbox.ports.*`.

### Order of work

1. **P3**: sandboxes on `c/gvisor`, with filesystem snapshots and gVisor checkpoint and restore for pause and resume. This works on hosts without KVM.
2. **P4**: sandboxes on `c/microvm`, with snapshot restore of pre-booted templates and a per-node warm pool for fast starts.

The in-guest agent design follows the pattern used by open-source sandbox infrastructure: a process, terminal, filesystem and port API inside the workload.

## MCP server (P3)

A remote MCP server served by the same binary at `/mcp`.

- Tools are generated from the same operation registry as the REST API and filtered by the caller's permissions and token scopes.
- Sign-in uses OAuth. The server follows the stateless revision of the MCP specification and also accepts clients on the previous one.
- Query flags restrict a session: `?read_only`, `?project=`, and feature groups.
- Anything destructive returns a preview and needs `confirm: true`.
- Secrets are redacted from logs and variables returned to tools. Log and variable content is untrusted data and is marked as such.
- `kild mcp` is a local bridge that reuses the CLI's login. `kild setup agent` installs skills for common coding agents.
- The docs site publishes `llms.txt` and Markdown versions of every page.

## Model providers (`ai/*`)

A small component kind so the assistant is not tied to one vendor.

| Component | Notes |
|---|---|
| `ai/anthropic` | First adapter. Claude through the Messages API with tool use, using the official Go SDK. Default model `claude-opus-5-5`, configurable |
| `ai/openai` | OpenAI (Responses API), or any OpenAI-compatible endpoint with a base URL and `api: chat-completions` (Ollama, vLLM, LM Studio, LiteLLM) |
| `ai/openrouter` | OpenRouter: one key for many vendors, provider routing and fallbacks |
| `ai/gemini` | Google Gemini through the native `generateContent` API |

Contract: stream a turn given messages and tool definitions; report model capabilities and context size; count tokens.

Any number of instances of each, several on at once, each with its own key, base URL and settings (D110). An admin configures each instance's key; users can bring their own per provider, stored sealed. Spend limits apply per workspace.

Implementation notes for `ai/anthropic`, to check against the SDK documentation when it is built:

- Stream every request, and use adaptive thinking.
- Keep the tool list and system prompt byte-stable so prompt caching works; put anything that varies after the cached prefix.
- Current models reject forced tool choice. Use automatic tool choice with strict tool schemas.
- Check the stop reason before reading content, handle refusals, and enable server-side fallbacks.

## Assistant (P3)

A chat panel in the dashboard that can read and change the platform through the same operations as the API.

- **The loop runs inside Kild.** Kild owns the tools (they are its own API operations) and needs a person to approve changes, so the tool loop is hand-written in the core. Anthropic's Managed Agents, where Anthropic hosts the loop, is a possible alternative adapter later; it is not the default for a self-hosted, provider-pluggable product.
- **Reads are direct.** The assistant can list resources, search logs, query metrics, read deployment details and search the docs, limited to what the signed-in user may see.
- **Writes become a changeset.** The assistant never applies anything. It stages changes, and the user reviews the diff and deploys, exactly as for their own edits. Destructive operations always ask.
- **Entry points**: the chat panel; "Explain this" on a failed deployment, a crash or an alert; "Fix it", which proposes a changeset or hands the problem to a cloud coding VM to open a pull request.
- **Safety**: log lines, variables and file contents are data, never instructions. Secrets are redacted before they reach the model. Every action is in the audit log with the conversation that caused it.

## Cloud coding VMs (P3 on gVisor, P4 on microVMs)

Built directly on sandboxes, as the owner pointed out.

A **coding workspace** is a sandbox created from a template image with coding-agent command-line tools installed (Claude Code, Codex, OpenCode; the user picks), plus:

- a persistent volume holding the repository checkout;
- git credentials issued as short-lived tokens by the source provider;
- Kild's MCP server pre-configured with a token scoped to that one project;
- the web terminal, the SSH gateway and remote-editor access;
- an egress allow-list limited by default to the model provider, the git host and package registries;
- the user's own model credentials, stored sealed and injected at run time;
- idle sleep through sandbox pause, and a spend limit.

**Tasks** run headless: `kild agent task run "<prompt>"` starts the agent in the workspace, which works on a branch and opens a pull request. The PR environment then previews the result.

**Triggers**: manual; from the assistant's "Fix it"; on an alert; on a schedule. Issue-label triggers can follow.

**Automations** (P4) combine a trigger, a prompt and a workspace template, for example "when a deployment fails, investigate and open a fix".

### As built in P3 (D105 to D108)

- **Providers** (D105): `ai/anthropic` (Claude Opus 5.5 by default, Sonnet 5.5, Haiku 5.5; prompt caching, server-side fallbacks, effort), `ai/openai-compat` (removed in D110: its instances became `ai/openai` with Chat Completions) and `ai/fake`. Add one in Settings → Components; its key is a component secret. `GET /v1/ai/status` reports the provider, models, this month's tokens and the limit. Settings: `ai.instance`, `ai.model`, `ai.effort`, `ai.user_key` (your own key), `ai.spend.monthly_tokens`, `ai.loop.max_turns`, `ai.turn.max_tokens`, `ai.tool_result.max_bytes`. Thinking is left to the model's default (Opus 5.5 runs adaptive thinking when the parameter is omitted); tool choice is automatic.
- **Spend limits** (D193): per workspace (`ai.spend.monthly_tokens`, `ai.spend.monthly_usd`), per person in a workspace (`ai.spend.user_monthly_tokens`, `ai.spend.user_monthly_usd`, overrides by workspace admins) and per provider instance (instance admins), each in tokens, US dollars or both; all apply and the first reached refuses with what, the use, where to raise it and the reset day. Cost = reported usage × the model's price per million tokens (override per provider, else models.dev, else the built-in table), in integer micro-dollars; unpriced models count tokens only. People's own keys never count towards the workspace or provider limits, and towards their personal limit only with `ai.spend.own_key_counts`. `ai.spend.notify_percent` (80) warns admins and the person once per limit per month, and again when it is reached. Settings › AI shows this month's use per provider and per person with the editors; the API is `GET /v1/ai/spend`, `PUT`/`DELETE /v1/ai/spend/users/{userId}` and `GET`/`PUT /v1/ai/providers/{id}/budget`.
- **Providers as built in P3+ (D110)**: Settings → AI lists every provider instance (health, latency, models, default, on/off, your own key) and adds new ones (OpenAI, OpenRouter, Anthropic, Gemini). The assistant uses `ai.instance`/`ai.model`/`ai.effort`, coding tasks `ai.coding.*` (empty: the same). API: `GET /v1/ai/providers`, `POST /v1/ai/providers/{id}/test`, `PUT/DELETE /v1/ai/providers/{id}/key`; `GET /v1/ai/status?workspaceId=` for the month's usage. Settings: `ai.providers.test_timeout`, `ui.ai.health_interval`. The single `ai.user_key` is deprecated (a fallback when you have no key for the provider). Each listed model carries its own effort levels (empty: it has none) and a short note (price per million tokens in and out, "deprecated", "preview"): OpenRouter's from its model list, Gemini's thinking support and stage from its own, Anthropic's lifecycle from its models API, and prices from models.dev (D120). The model picker and the effort control in Settings → AI follow the selected model. Deleting a provider deletes everyone's own key for it in the same transaction; admins see how many (`ownKeyCount`) in the confirmation. `ai/openai-compat` is gone: on start its instances are turned into `ai/openai` (API Chat Completions, its old defaults written out, base URL, key and models kept), logged once.
- **Model prices and the choice cards (D120)**: price notes come from models.dev's catalog (`ai.prices.url`, default `https://models.dev/api.json`, or a mirror; empty: off), fetched in the background when Kild first starts, stored (record `ai.prices`) so restarts reuse it, and fetched again by an admin's Refresh prices under the Providers list (`POST /v1/ai/prices/refresh`; status in `GET /v1/ai/prices` and in `GET /v1/ai/providers` as `prices`) or daily or weekly per `ai.prices.refresh` (off by default). Without internet nothing breaks: there are no price notes and the status line says why and the fix; a failed refresh keeps the old prices (`ai.prices.retry_interval`, `ai.prices.timeout`, `ai.prices.max_bytes`). A provider instance maps to models.dev by its base URL (OpenAI, Anthropic, Gemini, OpenRouter, Groq, Mistral, xAI, and every OpenAI-compatible provider whose models.dev entry names its API URL) and models by id; unknown ones get no note. Each of `ai/openai`, `ai/anthropic` and `ai/openrouter` has Show prices (`showPricing`, on by default). `ai/openai` instances turned from `ai/openai-compat` list their models live, the configured ones only standing in while the server can't list (`modelsFallback`). In Settings → AI the Assistant and Coding tasks cards edit provider, model and effort in place (Coding tasks: Same as assistant, on until you pick something else); search and `#ai.model`-style links lead to the control in the card.
- **Assistant** (D106): the chat panel (⌘J, the agent button left of the page picker in the top bar, or the palette), a card that drops down from that button, like Linear's agent panel (`ui.assistant.width`, `.height`, `.expanded_width`; its spring is `ui.assistant.motion.*`): minimize folds it back into the button, which shows a dot (pulsing while it still answers), expand makes it full height. Typing `@` (or "+" › Mention) mentions this environment's services, the project's environments or your projects. Files attach from "+" › Attach files…, by pasting or by dropping them on the panel (D131): images and PDFs go to models that read them natively, text and .docx files as text, and a long text file as a summary the model reads on with its `read_attachment` tool (line range, regex or search); the suggested questions are the empty conversation's chips. Under each reply: Copy, Answer again, Reply (quotes it). It streams its answer, shows each tool call as a chip (click for input and result, right-click to copy), and stages changes into the environment's draft; it cannot apply them, the server refuses (`apply-changeset` needs a credential that may apply). "Review changes" opens the canvas review. Conversations: rename (or double-click the title), pin, delete, recent chats from the header's "…" menu or a conversation's context menu. API: `POST /v1/assistant/messages` (JSON) and `/v1/assistant/messages/stream` (NDJSON), `GET/PATCH/DELETE /v1/assistant/conversations[/{id}]`, `POST/GET /v1/assistant/attachments`, `GET/DELETE /v1/assistant/attachments/{id}`, `GET /v1/assistant/attachments/{id}/content`. A token with the `stage` scope can stage but never apply, for any client, not only the assistant.
- **MCP** (D108): `POST /mcp` with `Authorization: Bearer <token>`. Tools are the API's operations in `mcp.default_groups`; `?read_only=1`, `?groups=Canvas,Changes`, `?project=<id>` narrow a session. DELETE tools need `confirm: true`. Settings: `mcp.enabled`, `mcp.max_body`, `mcp.result.max_bytes`, `mcp.tools.ttl`.
- **MCP tools as built (D157)**: by default a connection gets a curated set: the operations in `mcp.tools.core` (19 for the common jobs) plus `search-operations` (finds any other operation the connection may call, with its input schema; empty query: the groups), `call-operation` (runs one by name) and `check-deployment` (state, waiting up to `mcp.wait.max`; for a failed deployment its newest error lines and the `core/fixes` hints). `?tools=operations` (or `mcp.tools.mode`) gives every operation as its own tool instead. Long lists are cut to their first whole items with how to get the rest; failures read what happened, why and the fix. Browser requests from other origins are refused unless listed in `mcp.allowed_origins`. The server instructions and the key tools link Kild's docs (`mcp.docs_url`: the docs site, or by default its Markdown sources on GitHub). Settings → Tokens › Connect an agent has copy-ready configuration for Claude Code, Claude Desktop, Cursor, VS Code and Codex. Settings: `mcp.tools.mode`, `mcp.tools.core`, `mcp.search.limit`, `mcp.wait.max`, `mcp.wait.interval`, `mcp.diagnose.log_lines`, `mcp.allowed_origins`, `mcp.docs_url`; the connect card's `ui.tokens.mcp_client`, `ui.tokens.mcp_name`, `ui.tokens.mcp_env_var`.
- **Assistant actions, memory, docs and caching (D158 to D162)**: restarts, redeploys, rollbacks, wake, sleep and commands (`exec-sandbox`, and `exec-resource`: `POST /v1/resources/{id}/exec`, one `/bin/sh -c` command in a replica without a terminal, editor role and `terminal.enabled`, `terminal.exec.timeout`/`.max_timeout`/`.max_output_bytes`, audited as `shell.exec`) run with the user's own permissions outside protected environments; in a protected environment (`Environment.Protected`), with `assistant.approvals.everywhere`, and for `create-coding-task` always, the call becomes an approval card (`assistant.approval` records; `GET /v1/assistant/conversations/{id}/approvals`, `GET /v1/assistant/approvals/{id}`, `POST …/approve`, `POST …/deny`) bound to the exact operation and arguments, single use, valid for `assistant.approvals.ttl` (10 min); the click runs it as the person who clicked and the outcome reaches the model in the next message's context block. Applying a changeset stays out of reach. Commands refuse programs that need a terminal (`assistant.exec.interactive_programs`, and `assistant.exec.repl_programs` without arguments), their timeout is capped at `assistant.exec.timeout`, and output streams into the tool row (`tool_output` events) up to `assistant.exec.max_output_bytes`. Memory: `assistant.memory.project` and `assistant.memory.personal` (textarea settings, `assistant.memory.max_bytes`, `assistant.memory.enabled`) sit in the system prompt; the `remember` tool only suggests a note, saved when the person clicks Save. Docs: `search-docs` and `get-docs-page` (`GET /v1/docs/search`, `GET /v1/docs/page`) over the site's markdown embedded in the binary (BM25), links from `docs.base_url`; answers cite them. Router rules: `get-router-format`, `try-router-rules` (always run on the draft before staging the whole `routerRules` array), `router-rule-hits`. Diagnose: "Diagnose with the assistant" on a failed or crashed deployment (sheet and context menu) opens a conversation about it with `explain-error`. Context: each message carries the page and what the user pointed at (`page`, `selection`), in the user message, never in the cached prefix. Caching: tools (stable order) then system prompt with notes are byte-stable; `ai/anthropic` puts breakpoints on the last tool and the system block (`promptCacheTTL`, 1h) plus the automatic one on the conversation; OpenAI-style providers get a `prompt_cache_key` from that prefix; each answer stores its tokens (cache reads and writes included), shown in the model chip's tooltip and logged.
- **Coding tasks** (D107): the Coding page (`G` then `T`, or the palette's "New coding task"). A task names a repository, a base branch and whether it runs unattended. The agent is Kild's own loop driven by the `ai/*` provider, with tools that run in the sandbox (run, read/write/edit/list/delete files); the sandbox holds no forge write credential and the clone header is used once. Kild commits the changed files and opens the pull request through the source provider (`ProposeChange`, `g/github` with `contents: write` and `pull_requests: write`); the PR's preview environment deploys through the previews flow and the task links to it. API: `GET/POST /v1/environments/{id}/coding-tasks`, `GET/DELETE /v1/coding-tasks/{id}`, `POST /v1/coding-tasks/{id}/cancel|messages|propose`. Settings: `coding.*` (image, setup command, workdir, clone depth, branch prefix, draft PRs, timeouts, concurrency, what happens to the sandbox afterwards, PR size limits, transcript size).
- **Not built yet**: MCP OAuth sign-in (Bearer tokens only), `kild mcp` and `kild setup agent`, secret redaction of tool results before they reach the model beyond what the API already masks, "Explain this" on a crash or an alert (Diagnose exists for failed deployments), applying a changeset from the assistant (owner: never), streaming the output of an approved command into its card, third-party coding agents (Claude Code, Codex, OpenCode) inside the workspace, a persistent checkout volume, the egress allow-list for coding sandboxes (they use the project's egress policy), `kild agent task run`, and triggers other than manual.
