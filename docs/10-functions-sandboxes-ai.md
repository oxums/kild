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
| `f/wasm` | Isolate | WASI HTTP components in an embedded Wasmtime | P4 |
| `f/quickjs` | Isolate | Last, if ever: weak Node compatibility and recurring security fixes | Not scheduled |

The brief's other names are **presets of `f/source`**, each a shim and a base image:

| Preset | Phase |
|---|---|
| `f/node`, `f/bun`, `f/python` | P3 |
| `f/go`, `f/rust`, `f/php`, `f/ruby`, `f/jvm`, `f/dotnet` | P4 |

The brief said "start with Node.js, Python and OCI" but listed no Node runner; `f/node` is added as a preset. Adding a language is a shim and a base image, not a new component.

### Details

- **Dependencies**: inline imports with a pinned version, resolved to a lockfile at deploy time, with the resolved bundle stored so a deployment never depends on a package registry being up. Python uses inline script metadata.
- **Isolation**: isolates are not a security boundary. Each project gets its own runtime process, and the admin can require that process to run inside `c/gvisor` or `c/microvm`.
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
- **Call**: `/v1/functions/{id}/invoke/<path>` with a token that may deploy it; `/fn/{id}/<path>` without auth when it is public.
- **Handler** (isolate tier, and the Node/Bun shims), Workers-style: `export default { fetch(req, env, ctx), scheduled(event, env, ctx), queue(batch, env, ctx) }`; Python: the same names as functions in the entry file (`from kild import Response`). In a queue handler `message.retry()` or `batch.retryAll()` retries messages; throwing retries the whole batch.
- **Settings**: `functions.*` (timeouts, body size, invocation retention, schedule time zone, batch size), `queue.*` (visibility, retries, sizes), the runners' own component settings (binary paths, versions, images), and `ui.functions.*` for the editor.
- **Not built yet**: resolving `npm:`/`jsr:` imports to a lockfile at deploy time (local files are bundled; package imports are left to the runtime), a warm minimum, bindings of buckets and databases by name (variables are passed as the env), project-wide runtime processes, running isolate runtimes inside `c/gvisor`.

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

As built (P3, D90): `core/sandbox` keeps sandboxes as environment records and runs them on c/gvisor (`sandbox.backend`, else the first enabled c/gvisor, else the agent's, else c/fake in dev). HTTP: `/v1/environments/{id}/sandboxes` (list, create, `?wait=false` answers at once), `/v1/sandboxes/{id}` (get, delete, `pause`, `resume`, `timeout`, `exec`, `exec/stream` NDJSON, `terminal` WebSocket, `snapshots`), `/v1/environments/{id}/sandbox-snapshots` and `/v1/sandbox-snapshots/{id}`; files through the file browser API with the sandbox id. Pause is a checkpoint that stops the sandbox; resume restores it; a snapshot is a checkpoint that leaves it running, and creating with `snapshot` restores it into a new sandbox. Network modes: `isolated` (default `sandbox.network`) has internet under the project's egress policy and nothing else, `private` also joins the environment's network, `none` is loopback only. Limits and lifetimes are `sandbox.*` settings (CPU, memory, count per environment, `timeout`, `timeout_max`, `timeout_action` pause or delete, `paused_retention`). Live changes are `sandbox.updated` and `sandbox.deleted` (and `sandbox.snapshot.*`) on `env.<id>`. Generated TypeScript and Python clients are in `sdk/clients` (`just gen-sdk`). The Sandboxes tab lists them with time left, and opens each as a terminal, a Run view or its details.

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
- **Providers as built in P3+ (D110)**: Settings → AI lists every provider instance (health, latency, models, default, on/off, your own key) and adds new ones (OpenAI, OpenRouter, Anthropic, Gemini). The assistant uses `ai.instance`/`ai.model`/`ai.effort`, coding tasks `ai.coding.*` (empty: the same). API: `GET /v1/ai/providers`, `POST /v1/ai/providers/{id}/test`, `PUT/DELETE /v1/ai/providers/{id}/key`; `GET /v1/ai/status?workspaceId=` for the month's usage. Settings: `ai.providers.test_timeout`, `ui.ai.health_interval`. The single `ai.user_key` is deprecated (a fallback when you have no key for the provider). Each listed model carries its own effort levels (empty: it has none) and a short note (price per million tokens in and out, "deprecated", "preview"): OpenRouter's from its model list, Gemini's thinking support and stage from its own, Anthropic's lifecycle from its models API, and prices for Anthropic and OpenAI from the built-in tables since their APIs give none. The model picker and the effort control in Settings → AI follow the selected model. Deleting a provider deletes everyone's own key for it in the same transaction; admins see how many (`ownKeyCount`) in the confirmation. `ai/openai-compat` is gone: on start its instances are turned into `ai/openai` (API Chat Completions, its old defaults written out, base URL, key and models kept), logged once.
- **Assistant** (D106): the chat panel (⌘J, the agent button left of the page picker in the top bar, or the palette), a card that drops down from that button, like Linear's agent panel (`ui.assistant.width`, `.height`, `.expanded_width`; its spring is `ui.assistant.motion.*`): minimize folds it back into the button, which shows a dot (pulsing while it still answers), expand makes it full height. Typing `@` (or "+" › Mention) mentions this environment's services, the project's environments or your projects; "+" also holds the suggested questions. Under each reply: Copy, Answer again, Reply (quotes it). It streams its answer, shows each tool call as a chip (click for input and result, right-click to copy), and stages changes into the environment's draft; it cannot apply them, the server refuses (`apply-changeset` needs a credential that may apply). "Review changes" opens the canvas review. Conversations: rename (or double-click the title), pin, delete, recent chats from the header's "…" menu or a conversation's context menu. API: `POST /v1/assistant/messages` (JSON) and `/v1/assistant/messages/stream` (NDJSON), `GET/PATCH/DELETE /v1/assistant/conversations[/{id}]`. A token with the `stage` scope can stage but never apply, for any client, not only the assistant.
- **MCP** (D108): `POST /mcp` with `Authorization: Bearer <token>`. Tools are the API's operations in `mcp.default_groups`; `?read_only=1`, `?groups=Canvas,Changes`, `?project=<id>` narrow a session. DELETE tools need `confirm: true`. Settings: `mcp.enabled`, `mcp.max_body`, `mcp.result.max_bytes`, `mcp.tools.ttl`.
- **Coding tasks** (D107): the Coding page (`G` then `T`, or the palette's "New coding task"). A task names a repository, a base branch and whether it runs unattended. The agent is Kild's own loop driven by the `ai/*` provider, with tools that run in the sandbox (run, read/write/edit/list/delete files); the sandbox holds no forge write credential and the clone header is used once. Kild commits the changed files and opens the pull request through the source provider (`ProposeChange`, `g/github` with `contents: write` and `pull_requests: write`); the PR's preview environment deploys through the previews flow and the task links to it. API: `GET/POST /v1/environments/{id}/coding-tasks`, `GET/DELETE /v1/coding-tasks/{id}`, `POST /v1/coding-tasks/{id}/cancel|messages|propose`. Settings: `coding.*` (image, setup command, workdir, clone depth, branch prefix, draft PRs, timeouts, concurrency, what happens to the sandbox afterwards, PR size limits, transcript size).
- **Not built yet**: MCP OAuth sign-in (Bearer tokens only), `kild mcp` and `kild setup agent`, secret redaction of tool results before they reach the model beyond what the API already masks, "Explain this"/"Fix it" entry points, third-party coding agents (Claude Code, Codex, OpenCode) inside the workspace, a persistent checkout volume, the egress allow-list for coding sandboxes (they use the project's egress policy), `kild agent task run`, and triggers other than manual.
