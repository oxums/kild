# Tech stack

## Summary

| Layer | Choice |
|---|---|
| Core (server, agent, CLI) | Go, one static binary, no cgo |
| Component contracts | Protobuf, served with ConnectRPC, checked with `buf breaking` |
| Component config forms | JSON Schema 2020-12 plus a small set of UI hints |
| Public API | REST with OpenAPI 3.1 generated from Go code (Huma) |
| API client for the UI | Generated TypeScript client (hey-api/openapi-ts) |
| Realtime | One resumable server-sent event stream; WebSocket for terminals only |
| System database | SQLite by default (pure-Go driver); Postgres and MariaDB optional; CouchDB later, experimental |
| Jobs | A durable job table in the system database, run by Kild's own small job runner |
| Web UI | React 19, Vite 8, TypeScript |
| Default runtime | containerd 2 with crun |
| Default router | Caddy, embedded as a library |
| Builds | BuildKit daemon; Railpack and Dockerfile frontends |
| Image store | Embedded OCI registry, Kild's own (`core/registry`, not Zot). It also keeps the components of WebAssembly functions (D335) |
| Default telemetry store | VictoriaMetrics, VictoriaLogs, VictoriaTraces as supervised child processes |

## Language per module

| Module | Language | Why |
|---|---|---|
| `kild server` (API, reconcilers, scheduler, variable engine, activator) | Go | The libraries this domain needs are Go-first; one static binary; cross-compiles from Windows |
| `kild agent` (network, image service, workload supervision, SSH gateway) | Go | Same binary as the server; netlink, nftables and containerd clients are mature in Go |
| `kild` CLI | Go | Shares types and the API client with the server |
| Component contracts | Protobuf | One definition generates Go, TypeScript, Rust and Python SDKs |
| Web UI | TypeScript (React) | Best widget ecosystem for a canvas, terminal, charts and schema-driven forms |
| First-party components for `c`, `net`, `n`, `e`, `b`, `bc`, `s`, `v`, `g`, `o`, `ai`, `dns`, `chat`, `q`, `kv` | Go | They share libraries with the core and live in the same repo and release |
| Guest init and agent inside microVMs and sandboxes (`kild-init`) | Rust | It runs as PID 1 in every VM: a small static binary with low memory use and no garbage collector matters there |
| `f/wasm` runner (`f-wasm`) | Rust | Embeds Wasmtime, pinned to an LTS release and compiled with Cranelift. Wasmtime's component and `wasi:http` APIs are Rust-only (its C API, and so wasmtime-go, has no components), and cgo is banned from the core anyway. One process per node hosts every project's functions (D123). A Go component (`plugins/function/wasm`) starts and watches it (D334) |
| `f/workerd`, `f/deno` runners | Go adapter plus a TypeScript bootstrap | The runtimes are external binaries; the glue that loads user code is JavaScript |
| `f/source` language shims | The target language (Python, JavaScript, Ruby, PHP, Go, Rust, Java, C#) | Each shim is about a hundred lines that turn an HTTP request into a handler call |
| Native-library shim host | Go with purego | Loads C-ABI libraries without cgo, in its own process |
| Component SDKs | Go first, then TypeScript, Rust, Python | Order follows who is likely to write components |
| IaC SDK | TypeScript | Emits the same JSON document the YAML file maps to |
| Sandbox client SDKs | TypeScript and Python, generated from OpenAPI | What agent frameworks use |
| Installer | POSIX shell | Runs before anything else exists on the host |
| Docs site | Astro Starlight (MDX) | Static, fast, searchable |
| Tests of the UI as a whole | TypeScript (Bombadil) | Uses the real UI by itself and watches what always holds |
| Conformance kit | Go | Ships inside the CLI as `kild conformance` |

Rule for adding a language: a module gets a different language only when it is a separate process behind a contract and the language removes real work. Nothing in the core's own process is written in anything but Go.

## Core libraries (Go)

| Purpose | Library |
|---|---|
| Containers and images | `containerd/containerd/v2` client |
| Compose parsing | `compose-spec/compose-go/v2` |
| Builds | `moby/buildkit/client` |
| Image manipulation without a daemon | `google/go-containerregistry` |
| Network | `vishvananda/netlink`, `google/nftables`, `wgctrl` |
| Ingress | `caddyserver/caddy/v2` as a library, `certmagic` |
| Tailscale | `tailscale.com/tsnet` |
| Cloudflare | `cloudflare-go` |
| Kubernetes | `k8s.io/client-go` |
| RPC | `connectrpc.com/connect` |
| HTTP API | `danielgtaylor/huma/v2` |
| SQLite | `modernc.org/sqlite` (pure Go) |
| Postgres | `jackc/pgx` |
| MariaDB | `go-sql-driver/mysql` (pure Go) |
| CouchDB (experimental, P4b) | `go-kivik/kivik` (pure Go) |
| Queries and migrations | `sqlc` plus `goose`, one SQL file set per dialect (SQLite, Postgres, MariaDB) |
| Jobs | In-house: a leased-row job table behind the store interface. `riverqueue/river` was the first choice but supports only SQLite and Postgres |
| SSH gateway | `gliderlabs/ssh` over `x/crypto/ssh` |
| Auth primitives | `go-webauthn/webauthn`, `x/crypto/argon2`, `coreos/go-oidc` |
| Model provider (first adapter) | The official Anthropic Go SDK |
| Native library loading | `ebitengine/purego` |

Firecracker is driven through a client generated from its OpenAPI spec. The published Go SDK for it looked stale.

Do not depend on MinIO (its repository is archived) or on any library that needs cgo in the core binary.

## Frontend

| Concern | Choice |
|---|---|
| Framework | React 19 with the React Compiler on from day one |
| Build | Vite 8 |
| Routing | TanStack Router, as a plain single-page app |
| Server state | TanStack Query, patched by the event stream |
| Canvas | Kild's own engine (D39): one transformed DOM layer for nodes, one SVG layer for rope-physics wires |
| Components | shadcn/ui on Base UI, Tailwind 4 |
| Terminal | wterm (`@wterm/react`, DOM renderer, WASM VT core; D45) |
| Logs | TanStack Virtual over a fixed-size ring buffer |
| Charts | uPlot |
| Editor | CodeMirror 6 |
| Schema-driven forms | rjsf with the shadcn theme; a custom renderer if it gets in the way |
| Tables | TanStack Table |
| Command palette | cmdk, with Base UI Combobox as the fallback |
| i18n | Paraglide |
| Lint, format, test | Oxlint and oxfmt (or Biome), Vitest, Bombadil |
| Package manager | Bun (installs only) |

The bundle is embedded with `go:embed`, precompressed with Brotli and gzip, served with immutable caching for hashed assets and a single-page fallback for everything that is not under `/api`.

Svelte 5 was the close second. It lost on the missing JSON Schema form library and the smaller widget ecosystem.

## Repository layout

```
cmd/kild/                 entry point; role chosen by subcommand
core/                     api, domain, store, reconcile, vars, authz, events, jobs, activator
agent/                    netd, images, supervise, sshgw
proto/kild/<kind>/v1/     contracts, one package per component kind
sdk/go/  sdk/ts/  sdk/rust/  sdk/python/
plugins/<kind>/<name>/    first-party components
guest/init/               Rust guest init and agent
web/                      UI
templates/                database and app templates
test/conformance/  test/parity/  test/upgrade/
site/                     docs site
docs/                     this plan
```

One repository. Go workspaces for the backend, Bun workspaces for `web`, `sdk/ts` and `site`, a Cargo workspace for `guest` and `sdk/rust`.

## Toolchain

| Need | Tool |
|---|---|
| Tool versions | mise |
| Task runner | just |
| Protobuf | buf |
| Releases | GoReleaser (binaries, `.deb`, `.rpm`), cosign signatures, syft SBOM |
| Changelog | release-please |
| CI | GitHub Actions; Linux runners expose KVM for microVM tests |
