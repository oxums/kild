# P2b build: ownership and shared rules

How the P2b second wave (Linear OXU-644, spec in [17-adopted-features.md](17-adopted-features.md)) is split between parallel agents working in one tree. Read `CLAUDE.md` first; its rules apply to everything. P2 (`23-p2-build.md`) is committed in `3b3f797`; everything here builds on it. The P2b items are independent of each other and none is an exit criterion.

## Owners

Each agent builds its features end to end: server, API (Huma, documented, token-auth), live topics if needed, CLI where it fits, its own UI, and its parity checklist rows (`test/parity/checklist.json` plus a `p2b_<agent>_test.go`). New code goes in new packages and new files wherever possible.

| Agent | Scope (17-adopted-features.md sections) | Paths it owns |
|---|---|---|
| gates | Approvals and freeze windows; approve from GitHub (single PR comment); scheduled deploys; service dependencies | `core/gates/`, `core/deploy/deps*.go` (new), new `core/api/ops_gates*.go`, `web/src/gates/` |
| updates | Automatic updates for deployed apps: one update engine for image tags and template versions (track, mode, window, snapshot/backup before, soak, rollback, skip list, project defaults) | `core/autoupdate/` (extends P2's tag follower), new `core/api/ops_updates*.go`, `web/src/updates/` |
| envlife | Database branching; environment history (view and restore configuration); environment lifetimes; sleep schedules | new files in `core/envs/` (`branch*`, `history*`, `lifetime*`, `sleep*`), new `core/api/ops_envs_{branch,history,lifetime,sleep}*.go`, new files in `web/src/envs/` |
| router | Router rules (D27: block, redirect, respond, rewrite, headers, caching, route; challenge and rate limit are P3b); bring your own certificate; custom error and maintenance pages | `core/router/`, rule translation in the ingress plugin (new files), new `core/api/ops_router*.go`, `ops_certs*.go`, `web/src/router/` |
| runops | Cron monitoring; memory pressure policy; OOM kill threshold (`memorySoftLimit` capability); shared files and live reload for file mounts | `core/cronmon/`, new `core/deploy/{memory,oom,sharedfiles}*.go`, c/container memory settings (new files, capability is additive), new `core/api/ops_cronmon*.go`, `web/src/cronmon/`, new files in `web/src/panel/files/` |
| ui | Light and high-contrast themes (D29: every colour is already a token); canvas notes; architecture export | `web/src/styles/` (theme tokens), `web/src/theme/`, new `web/src/canvas/notes*`, `web/src/canvas/export*`, notes API in new `core/api/ops_notes*.go` |

Shared files (`go.mod`, `core/api/routes.go`, `core/api/api.go`, `cmd/kild/server.go`, `core/config/*.go`, `core/component/settings.go`, `core/domain/*`, `core/store/store.go` and `sqlite/` migrations, `core/api/schemas.go`, `web/src/app/router.tsx`, `web/src/shell/actions.ts`, `web/src/canvas/menus.ts`, `web/src/panel/*` tabs, `web/src/api/{types,http,queries,api}.ts`, `web/src/mock/*`, `docs/01-decisions.md`, `test/parity/checklist.json`): add, never rewrite or revert another agent's lines. Re-read right before editing. A new decision takes the next free D number at the moment you write it (D60 is the next free one now). New SQLite migrations take the next free goose number at the moment you write the file (00009 now); if two collide, the later writer renumbers its own. Store changes land in the SQLite, Postgres and MySQL stores together.

## Generated code

`buf generate` has `clean: true` and wipes `gen/` and `web/src/gen`. Run it only when `go build ./cmd/kild` passes, then immediately `bun run gen:api` (and `bun run gen:settings` after config changes) in `web/`. Never write placeholder copies of other agents' generated files; if the tree doesn't build because another agent is mid-edit, wait and retry. Contract changes stay backwards compatible, and the fake and conformance suite change in the same edit.

## Seams between agents

- Deploy gates: gates owns the decision "may this deploy start now" (approval, freeze window, schedule, dependency order). updates, envlife (lifetimes, sleep) and the existing deploy paths ask it through one function; nothing else re-implements a gate.
  Built (D64): the deploy engine calls `Gates.Check` from Queued for every deployment; work that starts before a deployment exists (automatic updates, sleep, wake, teardown) asks `Gates.MayStart(ctx, envID, trigger)`.
- Snapshots and backups before an update or a branch: call P2's `core/backup` and the storage snapshot API; never copy volumes directly.
- Notifications go through `core/notify`; dangerous actions are recorded in `core/audit` (P2).
- Theme: ui owns the tokens. Every other agent uses tokens only, never raw colours, so its screens work in all three themes.
- Asking another agent: message the lead, who relays. Don't edit another agent's paths beyond a one-line seam call.

## Process (owner's rules)

- No test or lint runs while working; compile only the packages you touched. Once at the end: the tests and lint for what you changed, through `scripts/heavy.sh <command>` (a machine-wide one-at-a-time lock).
- No demo runs: no WSL installs, no end-to-end demo scripts. Verify with targeted unit tests, the fakes and the parity harness (`KILD_PARITY=1 go test -run <yours> ./test/parity/` through heavy.sh). Report what was not verified.
- Don't start subagents of your own; six agents already share this machine. Stop every process you started, by PID.
- Never commit or push.

## Exit (lead, after all)

`just check`, `just e2e`, `just parity` green; OXU-644 updated with what each agent built and what was not verified.
