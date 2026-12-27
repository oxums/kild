# web/ internal contracts (P0 build)

Fixed module paths and exports so the UI subagents can work in parallel. Change a
contract only by telling the lead (agent U). Paths are relative to `web/src`.
Import with the `@/` alias. No barrel files: import from the module itself.

## Already written (lead) — use, don't rewrite

| Module | Exports |
|---|---|
| `api/types.ts` | Domain types: `Resource`, `Deployment`, `DeploymentState`, `EnvironmentView`, `Changeset`, `StagedChange`, `Variable`, `ComponentInstance`, `ComponentState`, `JsonSchema` (with `x-ui`, `x-secret`, `x-action`), `Icon`… |
| `api/api.ts` | `KildApi` interface (THE REST seam), `api` (active impl), `setApi`, `ApiError` |
| `api/queries.ts` | `qk` keys, `useProjects`, `useEnvironmentView`, `useResource(envId,id)`, `useStagedIds`, `useChangeset`, `useDeployments`, `useVariables`, `envQuery` |
| `live/stores.ts` | `metricsStore` (`get(id): MetricWindow`, `subscribe(id, f)`, `push`), `wireStore` (`get(a,b)`, `subscribe(f)`, `push`), `MetricWindow` (ring of typed arrays: `t netIn netOut mem cpu`, `count`, `at(k)`, `latest()`) |
| `settings/store.ts` | `useSetting(key)`, `getSetting(key)`, `subscribeSetting`, `settingSource`, `loadResolved`, `putResolved`, `allDefs`, `useSettingsVersion` |
| `settings/defs.gen.ts` | generated from `core/config/ui.go`: `SettingKey`, `SettingValues`, `settingDefs`. Regenerate: `bun run gen:settings` |
| `settings/server-defs.gen.ts` | generated with it: every other setting's definition, a chunk only the Settings page loads, so all rows are there before `GET /v1/config` has answered. Never import it statically |
| `lib/motion.ts` | `useSpring("snappy"|"bouncy"|"gentle")` → Motion transition, `springOf`, `useReduce()` |
| `lib/format.ts` | `bytes`, `rate`, `duration`, `ago`, `cores` |
| `lib/cn.ts` | `cn(...)` |
| `app/context.ts` | `getAppContext`, `setAppContext`, `useAppContext` (projectId, envId, selection, tab, view) |
| `actions/registry.ts` | `registerAction(s)`, `runAction(id, ctx?)`, `actionItem(id, ctx?, label?)` → `MenuEntry`, `allActions`, `Action`, `ActionCtx` |
| `ui/menu-types.ts` | `MenuEntry` (item / separator / label / submenu; `disabled` is a reason string) |

## Design system — agent DS (`ui/`)

All components: tokens from `styles/app.css` only (no raw hex), Base UI primitives, spring/CSS motion per the skills, reduced motion respected, no layout shift.

| Module | Exports (exact) |
|---|---|
| `ui/button.tsx` | `Button` props: `variant?: "primary"\|"secondary"\|"ghost"\|"danger"\|"outline"`, `size?: "xs"\|"sm"\|"md"\|"lg"\|"icon"\|"icon-sm"`, `icon?: LucideIcon`, `iconRight?: LucideIcon`, `pending?: boolean`, `onClick?: (e) => void \| Promise<unknown>` (a returned promise shows the **fill** spinner only after `ui.feedback.spinner_delay`), plus native button props. `IconButton` = Button with `size="icon"` and required `label` (tooltip + aria-label), optional `shortcut` |
| `ui/spinners.tsx` | `Spinner` props `{ kind: "classic"\|"fill"\|"scan"\|"atom"\|"trace"; size?: number; className?: string }` and `SpinnerClassic`, `SpinnerFill`, `SpinnerScan`, `SpinnerAtom`, `SpinnerTrace` (each `{size?, className?}`), recreated from loading.dev |
| `ui/tooltip.tsx` | `TooltipProvider` (once at root), `Tip({ content: ReactNode, shortcut?: string[], side?: "top"\|"bottom"\|"left"\|"right", disabled?: boolean, children: ReactElement })` |
| `ui/kbd.tsx` | `Kbd({ keys: string[] })` renders ⌘/Ctrl correctly per platform; `formatKeys(keys): string` |
| `ui/context-menu.tsx` | `ContextMenuHost` (once at root; also suppresses the browser menu everywhere and gives text inputs Cut/Copy/Paste/Select all), `openContextMenu(e: { clientX: number; clientY: number; preventDefault?(): void }, entries: MenuEntry[])`, `useContextMenu(get: () => MenuEntry[])` → `onContextMenu` handler, `MenuList` (renders `MenuEntry[]`, reused by dropdowns) |
| `ui/dropdown.tsx` | `DropdownMenu({ trigger: ReactElement, entries: MenuEntry[], align?: "start"\|"center"\|"end", side? })` |
| `ui/toast.tsx` | `Toaster` (once at root), `toast(opts: { title: string; description?: string; tone?: "neutral"\|"success"\|"danger"\|"info"; action?: { label: string; onClick(): void }; undo?: () => void \| Promise<unknown>; duration?: number; id?: string })` → id, `toast.dismiss(id)`, `toast.promise(p, { loading, success, error })` |
| `ui/confirm.tsx` | `ConfirmHost` (once at root), `confirm(opts: { title: string; body?: ReactNode; confirmLabel?: string; danger?: boolean; typeToConfirm?: string; hold?: boolean }): Promise<boolean>` (respects `ui.danger.skip_confirm`, `ui.feedback.typed_confirm`, `ui.feedback.hold_confirm`), `HoldButton({ onConfirm, children, duration? })` |
| `ui/dialog.tsx` | `Dialog({ open, onOpenChange, title, description?, children, footer?, size?: "sm"\|"md"\|"lg" })`, `Sheet({ open, onOpenChange, side?: "right"\|"bottom", title, description?, children, footer? })` |
| `ui/input.tsx` | `Input`, `Textarea` (forwardRef-free React 19 `ref` prop), `Field({ label, hint?, error?, children, htmlFor? })` (reserves the error line, no shift), `SearchInput` |
| `ui/segmented.tsx` | `Segmented<T extends string>({ value, onChange, items: { value: T; label?: string; icon?: LucideIcon; disabled?: string; title?: string }[], size?: "sm"\|"md", showLabel?: "all"\|"active" })` with a spring-animated pill |
| `ui/select.tsx` | `Select<T extends string>({ value, onChange, items: { value: T; label: string; icon?: ReactNode; hint?: string }[], placeholder?, className?, footer?: ReactNode })` |
| `ui/switch.tsx` | `Switch({ checked, onCheckedChange, disabled? })` |
| `ui/slider.tsx` | `Slider({ value, onChange, min, max, step?, unit? })` |
| `ui/tabs.tsx` | `IconTabs<T extends string>({ value, onChange, items: { value: T; label: string; icon: LucideIcon; disabled?: string }[] })` (icon-only, tooltip labels, animated indicator) and `Tabs` (text tabs, same API with optional icon) |
| `ui/empty-state.tsx` | `EmptyState({ icon?: LucideIcon; title: string; body?: ReactNode; action?: ReactNode })` |
| `ui/skeleton.tsx` | `Skeleton({ className })` (shimmer, sized by the caller to the content's line-height) |
| `ui/status.tsx` | `StatusDot({ state: DeploymentState \| "unknown" })`, `StatusLine({ state, label?, since? })` (dot or matching spinner + text in the state colour), `stateTone(state): "live"\|"building"\|"crashed"\|"old"`, `stateLabel(state)` |

## Live data and mock — agent L (`live/`, `mock/`, `api/http.ts`, `app/boot.ts`)

| Module | Exports |
|---|---|
| `live/socket.ts` | `interface LiveSocket` (subset of WebSocket: `binaryType`, `send(Uint8Array)`, `close(code?, reason?)`, `onopen/onmessage/onclose/onerror`, `readyState`), `wsSocketFactory(url?)` |
| `live/frames.ts` | `encodeClient(frame)`, `decodeServer(bytes)`, `encodeServer`, `decodeClient` (wrappers over `gen/kild/live/v1/live_pb.ts`) |
| `live/client.ts` | `LiveClient` (`start()`, `stop()`, `subscribe(topics, fromSeq?) → unsubscribe`, `on(topicPrefix, (ev: Event) => void) → off`, `status` + `subscribeStatus`, `lastSeq(topic)`), exponential reconnect with jitter (ui.live.reconnect_*), heartbeat from Hello, Resync → refetch callback, Goodbye retry_after |
| `live/ring.ts` | `RingBuffer<T>` (fixed capacity, push, pushMany, toArray, at, size, clear, version) |
| `live/logs.ts` | `logStore` (`append(resourceId, lines)`, `buffer(resourceId)`, `subscribe(resourceId, f)`), `useLogLines(resourceId)` |
| `live/sync.ts` | `connectLiveToQueries(client, queryClient)`: env events patch `qk.env` cache (resources, status, changeset, deployments), metrics → `metricsStore`, wires → `wireStore`, logs → `logStore`, `config.changed` → settings store; batched per `ui.live.flush` |
| `live/LiveProvider.tsx` | `LiveProvider({ children })`, `useLiveStatus(): "connecting"\|"open"\|"reconnecting"\|"offline"`, `useEnvLive(envId)` (subscribes `env.<id>`, `env.<id>.metrics`, `env.<id>.wires` while mounted), `useTopic(topic)` |
| `live/ReconnectPill.tsx` | `ReconnectPill` — calm pill with the **atom** spinner, shown after `ui.live.pill_delay` |
| `api/http.ts` | `createHttpApi(base = ""): KildApi` (fetch, cookie session, RFC 9457 errors → `ApiError`, Idempotency-Key on POST) |
| `mock/index.ts` | `startMock(): { api: KildApi; socketFactory: () => LiveSocket }` — full in-browser backend speaking protobuf frames |
| `app/boot.ts` | `boot(): Promise<{ mode: "live" \| "mock"; client: LiveClient }>`: `?mock=1` (sticky in sessionStorage, `?mock=0` clears) or unreachable server in dev → mock |

## Canvas — agent CV (`canvas/`)

`canvas/CanvasView.tsx`: `CanvasView({ envId, selection, onSelectionChange(ids), viewport?: {x,y,zoom}, onViewportChange(vp), onOpenResource(id, tab?) })`. Everything else in `canvas/` is the agent's. Registers its actions (`canvas.*`, `service.*` canvas-side) in `canvas/actions.ts`.

The canvas engine (no React Flow, D39) lives in `canvas/engine/`: `math.ts` (pure viewport, wheel, marquee, snapping, spatial-nav math; tested), `store.ts` (`CanvasStore`: positions, sizes, selection, viewport; per-channel subscriptions `pos:<id>`, `sel:<id>`, `drag:<id>`, `target:<id>`, `vp`, `ids`, `connect`), `camera.ts` (spring zoom/fit, wheel glide, pan momentum), `Surface.tsx` (all input), `NodeLayer.tsx` (culling, card shells), `Minimap.tsx`, `perf.ts` (dev or `?perf=1`: `await __kildPerf(200, 300)`). Wires: `canvas/WireLayer.tsx` + `wires.ts` + `rope.ts`.

Shared helpers added by U2: `lib/undo.ts` (`pushUndo`, `undo`, `redo`… — toasts with `undo` register automatically), `lib/binding.ts` (`bindingOf(settingKey)` for configurable shortcuts; use as a getter: `get shortcut() { return bindingOf("ui.shortcuts.undo"); }`), `ui/status.tsx` `serviceStatus` / `ServiceStatus`, `openContextMenu` accepts `shiftKey`/`button` (Shift+right-click → browser menu), `TabItem.shortcut`.

## Panel, screens, forms, settings — agent P (`panel/`, `forms/`, `screens/`, `settings/SettingsScreen.tsx`)

| Module | Export |
|---|---|
| `panel/ServicePanel.tsx` | `ServicePanel({ envId, resourceId, tab, onTabChange(tab), onClose })`; tabs `deployments \| variables \| metrics \| shell \| settings` |
| `forms/SchemaForm.tsx` | `SchemaForm({ schema: JsonSchema, value, onChange, onTest?: (v) => Promise<{ok,message}>, readOnly? })` |
| `screens/SignIn.tsx` | `SignInScreen()` |
| `screens/Setup.tsx` | `SetupScreen({ token?: string })` |
| `screens/CreateProject.tsx` | `CreateProjectScreen()` |
| `screens/ReviewSheet.tsx` | `ReviewSheet({ envId, open, onOpenChange })` (diff of staged changes, discard per change, message, Apply / Apply & deploy) |
| `screens/Components.tsx` | `ComponentsScreen()` (list) and `screens/ComponentPage.tsx` `ComponentPage({ id })` (live lifecycle + Configure via SchemaForm) |
| `screens/MetricsPage.tsx` | `MetricsPage({ envId })` |
| `settings/SettingsScreen.tsx` | `SettingsScreen({ query, onQueryChange })` |

## Shell — lead (`main.tsx`, `app/router.tsx`, `shell/`)

Top bar, nav pill, project/env selector, routes and URL state, command palette, shortcuts + cheat sheet, global actions (`nav.*`, `view.*`).

## Rules for everyone

- Read `CLAUDE.md` at the repo root. Its rules bind you.
- Every tunable value is a setting. Add yours in your OWN file `core/config/ui_<area>.go` (package config, same `ui(...)` helper and `ui.<area>.<name>` keys; `ui.go` is the lead's), then `bun run gen:settings`. Never edit another agent's settings file.
- Never poll. Live data arrives via `live/`.
- Context menus on every surface; every entry also reachable from the palette (register an Action).
