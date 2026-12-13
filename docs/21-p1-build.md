# P1 build: ownership and shared rules

How P1 (Linear OXU-633 to OXU-639, "Golden path, single node") is split between parallel agents working in one tree. Read `CLAUDE.md` first; its rules apply to everything. P0's split is in `19-p0-build.md` and still describes the existing layout.

## Owners

| Issue | Agent | Paths it owns |
|---|---|---|
| OXU-633 Agent and runtime | runtime | `cmd/kild-agent/` (or `core/agent/`), `plugins/container/container/` (`c/container`), `plugins/volume/dir/` (`v/dir`), `core/image/` (host image service), `proto/kild/container/`, a new `proto/kild/volume/` |
| OXU-634 Networking and ingress | net | `plugins/network/bridge/`, `plugins/egress/direct/`, `plugins/ingress/caddy/` (+ `n/regular`), `core/certs/`, `proto/kild/network/`, `proto/kild/ingress/` |
| OXU-635 Build and sources | build | `plugins/builder/{dockerfile,railpack}/`, `plugins/buildcache/{local,none}/`, `core/registry/`, `plugins/source/{github,upload}/`, `proto/kild/{builder,buildcache,source}/` |
| OXU-636 Deploy engine and variables | deploy | `core/deploy/`, `core/vars/`, `core/activity/`, `core/api/deploy.go`, `core/api/ops_deploy.go` and the fake pipeline it replaces |
| OXU-637 Observability | obs | `plugins/telemetry/victoria/`, `core/telemetry/` (log capture, cgroup metrics, HTTP logs), `proto/kild/telemetry/`, the metrics/wire producers in `core/live` |
| OXU-638 Dashboard on real data | ui | `web/` (except `web/src/screens/Setup*` and the doctor page), `core/config/ui*.go` |
| OXU-639 Install, wizard, doctor, CLI | install | `scripts/install.sh`, `deploy/systemd/`, `core/doctor/`, the setup wizard (`web/src/screens/Setup*`, `core/api/ops_setup*.go`), doctor page, new CLI command files in `cmd/kild/` |

Shared files (`go.mod`, `core/api/routes.go`, `cmd/kild/server.go`, `core/config/*.go` other than `ui*`, `docs/01-decisions.md`): add, never rewrite or revert another agent's lines. Re-read right before editing. A new decision takes the next free D number at the moment you write it.

## Contracts are the seams

Every component is built against its contract in `proto/kild/<kind>/v1` and must pass `kild conformance` for its kind. The fakes in `plugins/*/fake` keep working, so the deploy engine and UI can be built before the real components land, and the server picks the real or the fake component per instance (a config entry). A contract change: keep it backwards compatible, regenerate (`buf generate`, then `bun run gen:api` in `web/` because `clean: true` wipes `gen/openapi`), and update the fake and the conformance suite in the same change.

## Linux test host (owner's decision 2026-12-13)

Real runtime work is tested in the owner's WSL2 distro `Ubuntu` (kernel 5.15, systemd, cgroup v2, crun and runc installed, nft and iptables, no Go). Cross-compile on Windows (`GOOS=linux GOARCH=amd64 go build -o bin/linux/...`) and run with `wsl -d Ubuntu -u root -- <cmd>` (root without a password; the `/mnt/c/...` path reaches the repo).

This distro is the owner's own, shared by several agents at once, and Docker Desktop runs next to it. So:

- Prefix everything you create with your agent name: `kild-<agent>-*` for bridges, netns, nft tables, cgroups, directories under `/var/lib/kild-<agent>`, systemd units. Never flush or edit rules, tables, routes or interfaces you did not create.
- Clean up after every test run (a trap/defer, and a `cleanup` recipe that removes everything with your prefix).
- Never run `wsl --shutdown`, `wsl --terminate`, restart `systemd`, networking, Docker, or reboot; never `apt upgrade`. Installing a missing package with `apt-get install -y` is fine; say which in your report.
- Never kill processes you did not start (stop by PID).
- Ports: pick from your agent's range so you don't clash: runtime 18100–18199, net 18200–18299, build 18300–18399, deploy 18400–18499, obs 18500–18599, ui 18600–18699, install 18700–18799.

Certificates in development: `*.localhost` with Caddy's internal CA. The Let's Encrypt (ACME) path is built and unit-tested against a fake ACME server (Pebble); the public check happens later on a VPS.

## Exit (lead, after all)

`just check`, `just e2e`, each component's conformance run on the Linux host, and the golden path: a fresh project → paste a GitHub URL → build → deploy → reachable over HTTPS (local CA), with logs and metrics live in the dashboard.
