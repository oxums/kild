# P3 build: ownership and shared rules

How Phase 3 ("Breadth, functions and AI", [15-roadmap.md](15-roadmap.md)) is split between parallel agents working in one tree. Read `CLAUDE.md` first; its rules apply to everything. P2 and P2b are built (`3b3f797`, `0dee329` and the uncommitted work after it); everything here builds on them. Specs: [10-functions-sandboxes-ai.md](10-functions-sandboxes-ai.md), [04-component-system.md](04-component-system.md), [05-runtime-backends.md](05-runtime-backends.md), [06-networking.md](06-networking.md), [07-build-and-source.md](07-build-and-source.md), [11-platform-core.md](11-platform-core.md), [17-adopted-features.md](17-adopted-features.md).

## Waves

The owner's machine runs about three agents at once, so P3 runs in two waves of three. Wave 2 starts when wave 1 is done; `ai` needs `runtime`'s sandboxes.

## Owners

Each agent builds its features end to end: component(s), server, API (Huma, documented, token-auth), live topics if needed, CLI where it fits, its own UI, docs pages, and its parity checklist rows (`test/parity/checklist.json` plus a `p3_<agent>_test.go`). New code goes in new packages and new files wherever possible. Every new component ships with its fake and passes the conformance suite for its kind.

| Wave | Agent | Scope | Paths it owns | Exit criteria |
|---|---|---|---|---|
| 1 | net | `n/cf` (Cloudflare Tunnel), `n/ts` (Tailscale); router templates `n/nginx`, `n/traefik`, `n/envoy`; egress allow-lists and accounting in the core; `e/gateway`, `e/ts` | `plugins/ingress/{cf,ts,nginx,traefik,envoy}/`, `plugins/egress/{gateway,ts}/`, new `core/egress/`, `proto/kild/{ingress,egress,network}/` (additive), new `core/api/ops_egress*.go`, `ops_ingress*.go`, `web/src/egress/`, new files in `web/src/router/` | Reachable through Cloudflare Tunnel and Tailscale with no public port; outbound traffic leaves from a gateway's address |
| 1 | runtime | `c/gvisor` with checkpoint and restore; the sandbox API on `c/gvisor` with generated clients; the Sandboxes tab; `v/nfs`; architecture choice with emulation on `c/container` and in builds | `plugins/container/gvisor/`, `plugins/volume/nfs/`, new `core/sandbox/`, new `core/api/ops_sandbox*.go`, `sdk/` (generated clients), `web/src/sandboxes/`, arch/emulation as new files in `plugins/container/container/`, `core/build/` and builder plugins (additive) | Sandbox created, runs a command, paused, resumed, snapshotted without KVM; arm64 project builds and runs on amd64, labelled emulated |
| 1 | functions | `f/oci`; `f/source` with Node, Bun and Python presets; `f/workerd` and `f/deno` sharing one adapter and TypeScript bootstrap; triggers (HTTP, schedule, queue), the scheduler and the table-backed queue; the in-dashboard editor | `plugins/function/{oci,source,workerd,deno,fake}/`, `proto/kild/function/`, new `core/functions/`, new `core/queue/`, new `core/api/ops_functions*.go`, `ops_queue*.go`, `web/src/functions/` | A dashboard-written function answers HTTP, a schedule and a queue message; the same function deploys on `f/workerd` and `f/deno` |
| 2 | ai | `ai/anthropic`, `ai/openai-compat`; the MCP server; the assistant (proposes changesets, never applies); coding workspaces and headless tasks on sandboxes | `plugins/ai/`, `proto/kild/ai/`, new `core/ai/`, `core/mcp/`, `core/assistant/`, `core/coding/`, new `core/api/ops_ai*.go`, `ops_mcp*.go`, `ops_coding*.go`, `web/src/assistant/`, `web/src/coding/` | Assistant adds a database as a reviewable changeset it cannot apply; a headless task opens a PR whose preview deploys |
| 2 | components | Drop-in packages; the native-library shim host; the TypeScript SDK; published support tiers; platform feature flags | `core/component/` (package loading, shim host: new files), new `cmd/kild-shim/`, `sdk/ts/`, new `core/flags/`, new `core/api/ops_flags*.go`, `ops_packages*.go`, `web/src/components/`, `web/src/flags/` | A dropped-in package loads, a native library loads through the shim; crashing either leaves the platform running |
| 2 | sources | `g/gitlab`, `g/gitea`, `g/git`; `s/hf`; `b/nixpacks`; imports from Railway, then Heroku and CapRover; an instance status page | `plugins/source/{gitlab,gitea,git}/`, `plugins/storage/hf/`, `plugins/builder/nixpacks/`, new `core/imports/`, new `core/statuspage/`, new `core/api/ops_imports*.go`, `ops_status*.go`, `web/src/imports/`, `web/src/statuspage/` | (none of its own; breadth) |

Shared files (`go.mod`, `core/api/routes.go`, `core/api/api.go`, `cmd/kild/server.go`, `cmd/kild/components*.go`, `core/config/*.go`, `core/component/settings.go`, `core/component/builtins*.go`, `core/domain/*`, `core/store/store.go` and the SQLite/Postgres/MySQL stores and migrations, `core/api/schemas.go`, `core/api/views.go`, `web/src/app/router.tsx`, `web/src/shell/actions.ts`, `web/src/canvas/menus.ts`, `web/src/panel/*` tabs, `web/src/api/{types,http,queries,api}.ts`, `web/src/mock/*`, `docs/01-decisions.md`, `test/parity/checklist.json`): add, never rewrite or revert another agent's lines. Re-read right before editing. A new decision takes the next free D number at the moment you write it (D88 is the next free one now). New migrations take the next free goose number at the moment you write the file; if two collide, the later writer renumbers its own. Store changes land in the SQLite, Postgres and MySQL stores together.

## Generated code

`just gen` runs buf with `clean: true` (it wipes `gen/` and `web/src/gen`) and then `bun run gen`. Never run buf alone. Run it only when `go build ./cmd/kild` passes, through `scripts/heavy.sh`. Never write placeholder copies of other agents' generated files; if the tree doesn't build because another agent is mid-edit, wait and retry. After config changes: `go run ./cmd/kild gen-docs`; after API view or schema changes: `KILD_UPDATE_MOCK=1 go test ./core/api/ -run TestMockSchemaMirror`. Contract changes stay backwards compatible, and the fake and conformance suite change in the same edit.

## Seams between agents

- Container backends: `runtime` owns `c/gvisor`; `functions`' `f/oci` and `ai`'s coding workspaces run through the container component contract (the chosen backend), never by calling runsc directly. Sandboxes are `runtime`'s API; `ai` uses it.
- Builds: `functions`' `f/source` builds through the existing builder components; `runtime` adds the target platform to build requests; `sources`' `b/nixpacks` is one more builder.
- Egress: `net` owns allow-lists and accounting in the core; `runtime`'s sandboxes and `functions`' runners declare their egress through it, and default to the project's policy.
- Schedules and queues: `functions` owns the scheduler and the table-backed queue (`core/queue/`), behind an interface; P3b's `q/*` resources replace it for apps later. Existing cron jobs (`core/cronmon`, deploy cron) keep working.
- Changesets: `ai`'s assistant proposes through the existing draft and changeset API with a token that cannot apply; nothing new bypasses review.
- Feature flags: `components` owns `core/flags/`; until it exists, wave 1 gates new surfaces with config entries.
- Notifications go through `core/notify`, dangerous actions are recorded in `core/audit`, deploy decisions go through `core/gates`, snapshots and backups through `core/backup` and the storage snapshot API.
- Theme: every agent uses tokens only, never raw colours.
- Asking another agent: message the lead, who relays. Don't edit another agent's paths beyond a one-line seam call.

## Process (owner's rules)

- No test or lint runs while working; compile only the packages you touched. Once at the end: the tests and lint for what you changed, through `scripts/heavy.sh <command>` (a machine-wide one-at-a-time lock).
- No demo runs: no WSL installs, no end-to-end demo scripts, no real third-party accounts (Cloudflare, Tailscale, model providers, GitHub). Verify with targeted unit tests, fakes, the conformance suite and the parity harness (`KILD_PARITY=1 go test -run <yours> ./test/parity/` through heavy.sh). Report what was not verified.
- Never touch the owner's dev instance (`kild-dev`, `/opt/kild-dev`) and never run `just dev-real` recipes.
- Don't start subagents of your own. Stop every process you started, by PID.
- Never commit, branch, stage or push; leave the git index alone.

## Exit (lead, after all)

`just check`, `just e2e`, `just parity` green; the P3 exit criteria in [15-roadmap.md](15-roadmap.md) each covered by a parity or conformance test, with what needs real accounts or hardware listed as not verified.
