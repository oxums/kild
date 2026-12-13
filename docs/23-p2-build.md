# P2 build: ownership and shared rules

How P2 (Linear OXU-640 to OXU-643, "Railway parity") is split between parallel agents working in one tree. Read `CLAUDE.md` first; its rules apply to everything. P0's and P1's splits are in `19-p0-build.md` and `21-p1-build.md` and still describe the existing layout. P1 is committed (`26a58b9`); everything here builds on it.

## Owners

Each agent builds its feature end to end: server, API (Huma, documented, token-auth), live topics if needed, CLI where it fits, and its own UI. New code goes in new packages and new files wherever possible.

| Issue | Agent | Scope | Paths it owns |
|---|---|---|---|
| OXU-640 | envs | Duplicate, sync, protection; watch paths; root directory; wait for CI (D17); PR environments; fork PRs wait for approval with no secrets (D15) | `core/envs/`, `core/previews/`, new `core/api/ops_envs_*.go`, `core/api/ops_previews*.go`, `web/src/envs/`, `web/src/previews/` |
| OXU-640 | teams | Component grants, quotas, invites, SSO (OIDC with discovery + GitHub, group-to-role mapping, SSO-only mode), audit log | `core/teams/`, `core/quota/`, `core/sso/`, `core/audit/`, new `core/api/ops_team*.go`, `ops_sso*.go`, `ops_audit*.go`, `web/src/team/`, `web/src/audit/` |
| OXU-641 | data | Database templates with quick add, explorer, pooling toggle, extensions panel; template format, gallery, Compose and `.env` import | `plugins/database/`, `core/templates/`, `core/dbx/` (explorer), new `core/api/ops_db*.go`, `ops_templates*.go`, `web/src/data/`, `web/src/templates/`, `templates/` |
| OXU-641 | storage | S3 gateway; `s/local`, `s/s3`, `s/r2`; `v/btrfs`, `v/zfs` with snapshots | `core/s3gw/`, `plugins/storage/`, `plugins/volume/{btrfs,zfs}/`, `proto/kild/storage/`, new `core/api/ops_buckets*.go`, `ops_snapshots*.go`, `web/src/buckets/` |
| OXU-641 | backup | Volume and DB backups, schedules, staged restore, restore tests; instance export/import/DR; Postgres and MariaDB as system DB, export/import between engines | `core/backup/`, `core/dr/`, `core/store/postgres/`, `core/store/mysql/`, new `core/api/ops_backup*.go`, `cmd/kild/backup*.go`, `cmd/kild/export*.go`, `web/src/backups/` |
| OXU-642 | runtime | File mounts (D24, D46 file tabs); serverless mode with the activator; cron jobs; pre-deploy command; replicas on one node with internal LB; TCP and UDP ports | `core/activator/`, `core/lb/`, file-mount and cron parts of `core/deploy/` (new files), `web/src/panel/files/`, new `core/api/ops_files*.go` |
| OXU-642 | docker | `c/docker` for Docker and Podman (D49, `05-runtime-backends.md`) | `plugins/container/docker/`, `cmd/kild/components_docker.go` |
| OXU-642 | access | Web terminal and the Shell tab with wterm (D45); file browser for services and volumes (D26), volume menu Browse files and Snapshot (calls storage's snapshot API); SSH gateway with port forwarding and file copy (D19); bulk actions with typed confirmation | `core/terminal/`, `core/filebrowser/`, `core/sshgw/`, new `core/api/ops_shell*.go`, `ops_fs*.go`, `web/src/shell-tab/`, `web/src/files/`, `web/src/bulk/` |
| OXU-642 | buildx | `b/gh` (D9); `bc/registry`, `bc/s3`; cache usage screen; pull-through cache; image auto-update | `plugins/builder/gh/`, `plugins/buildcache/{registry,s3}/`, `core/registry/` (pull-through, additive), `core/autoupdate/`, new `core/api/ops_cache*.go`, `web/src/cache/` |
| OXU-643 | api | Token types incl. federation; signed webhooks; notifications; IaC plan/apply/pull (D8), `kild plan` clean after `kild pull` for every example | `core/tokens/`, `core/webhooks/`, `core/notify/`, `core/iac/`, new `core/api/ops_tokens*.go`, `ops_webhooks*.go`, `ops_notify*.go`, `cmd/kild/iac*.go`, `examples/`, `web/src/tokens/`, `web/src/notify/` |
| OXU-643 | obs | Traces, OTLP receiver, exporters, dashboards, monitors and alerts (alerts deliver through api's notifications) | `core/traces/`, `core/otlp/`, `core/monitors/`, `plugins/telemetry/victoria/` (traces, additive), `proto/kild/telemetry/` (additive), new `core/api/ops_traces*.go`, `ops_monitors*.go`, `web/src/traces/`, `web/src/dashboards/`, `web/src/monitors/` |
| OXU-643 | ops | One-click self-update with rollback; release channels; upgrade tests from every release; public docs site (Astro Starlight with `llms.txt` and Markdown exports, in `site/`); the 11-platform-core parity checklist as E2E tests (harness first, tests as the areas land) | `core/update/`, `cmd/kild/update*.go`, `site/`, `test/parity/`, `web/e2e/parity/`, `.github/workflows/release*` |

Shared files (`go.mod`, `core/api/routes.go`, `core/api/api.go`, `cmd/kild/server.go`, `core/config/*.go`, `core/component/settings.go`, `core/domain/*`, `core/store/store.go` and `sqlite/` migrations, `web/src/app/router.tsx`, `web/src/shell/actions.ts`, `web/src/canvas/menus.ts`, `web/src/api/{types,http,queries,api}.ts`, `web/src/mock/*`, `docs/01-decisions.md`, `docs/11-platform-core.md`): add, never rewrite or revert another agent's lines. Re-read right before editing. A new decision takes the next free D number at the moment you write it (D52 is the next free one now). New SQLite migrations take the next free goose number at the moment you write the file; if two collide, the later writer renumbers its own.

## Generated code

`buf generate` has `clean: true` and wipes `gen/` and `web/src/gen`, so it can hide other agents' generated files for a moment. Run it only when `go build ./cmd/kild` passes, then immediately `bun run gen:api` (and `bun run gen:settings` after config changes) in `web/`. Never write placeholder copies of other agents' generated files; if the tree doesn't build because another agent is mid-edit, wait and retry. Contract changes stay backwards compatible, and the fake and conformance suite change in the same edit.

## Seams between agents

- Snapshots: storage owns `v/btrfs`/`v/zfs` and the snapshot API; access's "Snapshot" menu item and backup's volume backups call it.
- Notifications: api owns `core/notify`; obs's alerts, envs's preview events and ops's update notices send through it.
- Quotas: teams owns `core/quota`; runtime (replicas), storage (bucket size) and data (DB size) check through it.
- Audit: teams owns `core/audit`; every agent records its dangerous actions there once it exists (until then, the existing activity feed).
- Templates: data owns the template format; envs's duplicate and api's IaC reuse its document code where they overlap.
- Asking another agent: message the lead, who relays. Don't edit another agent's paths beyond a one-line seam call.

## Linux test host

Same host and rules as P1 (`21-p1-build.md` › Linux test host): the owner's WSL2 `Ubuntu`, root via `wsl -d Ubuntu -u root -- ...`, prefix everything `kild-<agent>-*`, clean up after every run and check it's clean, never flush others' rules, never `wsl --shutdown`/`--terminate`, never restart systemd, networking or Docker, no `apt upgrade` (apt-get install is fine, report it), never kill processes you didn't start. P1's agent and units may be installed there by a P1 test; don't touch them. Run scripts from files, not long `sh -c` strings (variables expand early).

Docker Desktop runs next to the distro. The docker agent creates only labelled, prefixed objects (`kild-docker-*`) and never prunes or removes anything it didn't create. Podman may be installed with apt-get.

Ports per agent: envs 19000–19099, teams 19100–19199, data 19200–19299, storage 19300–19399, backup 19400–19499, runtime 19500–19599, docker 19600–19699, access 19700–19799, buildx 19800–19899, api 19900–19999, obs 20000–20099, ops 20100–20199.

External services are faked locally: S3 and R2 against MinIO (or an S3-compatible Go fake), SSO against a local OIDC provider (Dex or a Go test IdP), GitHub against the existing GitHub fake, SMTP against a local catcher. Nothing is sent to real third parties.

## Exit (lead, after all)

`just check`, `just e2e`, conformance for every new component on the Linux host, the P1 golden path still green, and the P2 exits from Linear:
- a PR creates a preview with its own URL and removes it on merge;
- a Postgres template wired by one edge, backed up, restored into another environment;
- an instance restored onto a fresh host from an export;
- `kild plan` clean after `kild pull` for every example;
- the parity checklist passes as E2E tests.
