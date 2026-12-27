# Kild web

The dashboard. React 19 + React Compiler, Vite, TanStack Router and Query, our own canvas engine (`src/canvas/engine`), Base UI + Tailwind 4, Motion, uPlot, cmdk. Design: `docs/18-ui-design.md`. Internal module contracts: `CONTRACT.md`.

## Run

```sh
cd web
bun install
bun run dev            # http://localhost:5173 — proxies /v1 (HTTP + WebSocket) to the Go server
```

- The server address comes from `KILD_PORT` (default `7680`) or `KILD_API` (full URL). Start it with `go run ./cmd/kild dev` (or `just dev` for both). Without `?mock`, the app talks to it through the proxy: REST, the session cookie (`kild_session` over http; `__Host-kild_session` only over HTTPS) and the `/v1/live` WebSocket (binary protobuf frames).
- **Mock backend**: open `http://localhost:5173/?mock=1`. It runs entirely in the browser and speaks the same protobuf frames and REST shapes as the server. `?mock=0` switches back. In dev, an unreachable server falls back to the mock automatically. `?mockState=signedout` and `?mockState=setup` show the sign-in and first-run screens (setup token `kild-setup-demo`); `?mockState=recovery` is an owner who hasn't saved the recovery key yet. `?mockPool=off`, `empty`, `many`, `error` and `loading` show those states of the warm sandboxes card in Settings > Sandboxes. In the mock, any password of 4+ characters is right except one containing "wrong".
- `/dev/ui` is the component gallery.

## Scripts

| Script | Does |
|---|---|
| `bun run typecheck` | `tsc` strict |
| `bun run lint` | Oxlint |
| `bun run test` | Vitest |
| `bun run build` | typecheck + production bundle in `dist/` |
| `bun run gen` | `gen:settings` + `gen:api` |
| `bun run gen:settings` | `core/config/ui*.go` → `src/settings/defs.gen.ts`, the other settings → `src/settings/server-defs.gen.ts` |
| `bun run gen:api` | the server's OpenAPI spec → `gen/openapi/kild.json` → typed client in `src/gen/api` (used by `src/api/http.ts`) |

The protobuf TypeScript in `src/gen/kild` is not made here: run `just gen-proto` (`buf generate`) at the repo root.

## Settings

Every tunable UI value is a `ui.*` setting registered in Go (`core/config/ui.go` and `core/config/ui_<area>.go`) with `ClientVisible()` and user scope. The generator writes typed keys and defaults to `src/settings/defs.gen.ts`; at runtime the server's resolved values (default → instance → user) override them. Read with `useSetting(key)` / `getSetting(key)`. The Settings screen lists every client setting.
