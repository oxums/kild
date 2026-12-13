# P0 build: ownership and shared interfaces

How the P0 work (Linear OXU-628 to OXU-632) is split between parallel agents working in one tree. Read `CLAUDE.md` first: its rules apply to everything here.

## Fixed before the split (do not change without the owner)

| Piece | Where | Notes |
|---|---|---|
| Go module | `go.mod`, module `github.com/lu2000luk/kild` | Shared. Add deps with `go get`; run `go mod tidy` if another agent's change breaks the build. Never revert another agent's lines |
| Config system | `core/config` | Every tunable is a `config.New*` declared next to the code that uses it. Keys are dotted: `<area>.<thing>.<name>` (`live.flush.interval`, `ui.canvas.wire.stiffness`). UI-only settings are registered in Go too (in `core/config/ui.go`, owned by the UI agent) with `ClientVisible()` so they are served, overridable per user, and editable in Settings |
| Live protocol | `proto/kild/live/v1/live.proto` | WebSocket `GET /v1/live`, binary protobuf frames, topic pub/sub. Topic names are listed in the file |
| Codegen | `buf.yaml`, `buf.gen.yaml`, output `gen/` (Go) and `web/src/gen/` (TS) | `buf generate` regenerates everything; it is idempotent, so concurrent runs are harmless |
| CLI root | `cmd/kild/main.go` | Each role adds a file with `func init() { root.AddCommand(...) }` |

## Owners

| Area | Owner | Paths |
|---|---|---|
| Component system | agent A | `proto/kild/{component,container,network,ingress,builder,buildcache,source,telemetry}/v1`, `core/component`, `sdk/go`, `plugins/*/fake`, `test/conformance`, `cmd/kild/conformance.go` |
| Store, domain, events, jobs | agent B | `core/domain`, `core/store` (interface, SQLite, migrations, shared test suite), `core/events` (outbox + in-process bus), `core/jobs`, config.Store implementation |
| UI | agent U | `web/`, `core/config/ui.go` |
| Repo, toolchain, CI | agent R | `mise.toml`, `justfile`, `.github/`, `.goreleaser.yaml`, `scripts/`, root `README.md` |
| Auth, API, live hub, dev mode | agent C (after B) | `core/auth`, `core/authz`, `core/api`, `core/live`, `cmd/kild/{server,dev}.go`, generated TS client |
| Integration and exit criteria | lead, after all | `test/e2e` |

Touching another owner's path: only to fix a compile error your change caused, and say so in your report.

## Decisions taken for P0

- Live data uses one WebSocket with protobuf and topic subscriptions (D35). The SSE endpoint in `11-platform-core.md` becomes the HTTP-stream form of the same events.
- SQLite through a pure-Go driver, so Windows dev needs no C compiler.
- Animation: Motion for springs and layout animation; CSS for the simple cases.

## Contract gaps found in P0 (fix before contracts leave "unstable", end of P2)

- builder: no reattach to a build still running after a restart; how a cancelled Build stream ends is unspecified (the fake returns Canceled).
- ingress: no status stream (callers poll), no basic auth on HTTP routes, no separate call for the exposure role.
- network: DeleteNetwork with live attachments is unspecified (the fake refuses).
- telemetry: SearchLogs cursor semantics undefined.
- source: no event for a deleted branch or tag.
- buildcache: only one fallback scope.
- component.v1: cannot tell "no desired state" from "empty desired state" in Reconcile.
- container: Files, PortForward, NetworkAttach, Volume calls and Checkpoint are left out until the phases that need them.
