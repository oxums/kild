# UI and UX

The stack is listed in [02-tech-stack.md](02-tech-stack.md). This file covers how the interface behaves.

## Principles

1. **Nothing is destructive without a preview.** Every change is staged, diffed, then applied.
2. **One action model.** The UI, the command palette, the CLI, the API and the assistant call the same typed operations. That gives keyboard parity and makes undo practical.
3. **Infer, then confirm.** Detect the port, builder, healthcheck path and variables. Always show what was guessed and let the user change it.
4. **Progressive disclosure.** Every resource has Basic, Advanced and Raw tabs. Raw is the document itself.
5. **Every view has a URL**, including filters, queries and time ranges.
6. **Optimistic and live.** Edits apply instantly and roll back on failure; status streams in. No full page reloads.
7. **Capability-aware.** If the chosen component cannot do something, the control is disabled with the reason.
8. **Keyboard first**, fully navigable, with visible focus, a dark theme built on tokens (light and high-contrast in P2b, D29). Desktop only (D30). Look and layout are in [18-ui-design.md](18-ui-design.md).

## Realtime model

The client keeps server data in the query cache. One event stream delivers ordered patches (`seq`, `kind`, `id`, `patch`) that are applied to the cache directly. Mutations are optimistic with rollback. On reconnect the client resumes from its last sequence number; if the gap is too old it refetches.

A refresh that fails keeps what is on the page (D510). One pill at the bottom says "Couldn't refresh. This is from 14:32.", with Try again, and goes by itself. Only the first load, a page nobody may see any more and a thing that is gone show an error in place of the content. A screen needs nothing for that: `web/src/app/old-data.ts` does it for every query. Set `meta: { asks: true }` on a query whose failure decides something, such as a test button, what a restore, a sync or an upgrade would do, or the time an undo has left: otherwise the screen takes the old answer for a new one.

This is the same idea as a sync engine without requiring one, and it works with either system database.

Rules that keep it fast:

- Live status never flows through the canvas node array. Each node subscribes to its own slice of state by resource id; positions change only when the user drags.
- Log lines never enter the query cache. They live in a fixed-size ring buffer feeding a virtualised list.
- Time series use uPlot and nothing heavier.
- One multiplexed event connection per tab, with separate streams for logs and terminals.

## What applying needs

Each staged change carries its impact (D74, [20-service-settings.md](20-service-settings.md#what-a-change-needs)): `none` takes effect at once, `restart` restarts with the running image (no rebuild), `deploy` builds. Changes that need nothing apply as soon as they are staged (`envs.changes.instant_apply`), so the form's Stage button reads **Apply** when every edit is such a change; the canvas pill reads **Deploy**, **Restart** or **Apply** for the most the draft needs, with a tooltip saying why; Review shows a Deploy, Restart or Instant badge per change and its primary action follows. Words swap in place inside a slot as wide as the widest word, with a short spring and blur, so nothing moves.

## Canvas

- Resources as nodes, with status, replica count, domain and a staged-change highlight.
- Edges are derived only (D42): from variable references (`${{ Service.VAR }}`) and from observed traffic, which expires after `net.wires.traffic_ttl` (4 h) without exchange. Nothing is wired by hand: to connect two services, reference one from the other in a variable.
- Groups that collapse. Multi-select. Copy and paste within and across environments. Minimap. Auto-layout.
- An environment switcher, with a diff overlay between two environments.
- A list view as an equal alternative for projects with many services.
- Wires with spring physics and a live traffic bubble on hover, a floating bar with add, zoom and staged changes, and a custom context menu everywhere. See [18-ui-design.md](18-ui-design.md).

## Quality-of-life catalogue

Ranked by impact for the effort. S, M, L are rough sizes.

| # | Feature | Size | Phase |
|---|---|---|---|
| 1 | Staged changes bar with review and deploy | M | P1 |
| 2 | Deploy from anything: one box that recognises a GitHub URL, an image, Compose YAML, a `docker run` command, or a dropped folder or archive | M | P1 |
| 3 | Variable editor: table and raw views, reference autocomplete, shared and sealed variables | M | P1 |
| 4 | Suggested variables and one-click wiring to a database | M | P1 |
| 5 | Setup wizard that inspects the host and proposes components | M | P1 |
| 6 | Command palette with every action and resource, plus navigation shortcuts | S | P0 |
| 7 | Detected build plan shown before the first build | S | P1 |
| 8 | One-click rollback, redeploy, restart and abort on every deployment | S | P1 |
| 9 | Deployment diff: commits, config, variables, image digest, components used | M | P1 |
| 10 | Log explorer with one query language, context, download and share links | L | P1 basic, P2 full |
| 11 | Doctor page: per-component health, DNS and certificate checks, disk, a copyable diagnostic bundle | M | P1 |
| 12 | Templates gallery that asks only for required inputs and generates secrets | M | P2 |
| 13 | Preview environments per pull request | L | P2 |
| 14 | Compose and `.env` import with a per-field report | M | P2 |
| 15 | Backups screen: schedules, destinations, restore points, test restore | M | P2 |
| 16 | Notifications per event and per channel | S | P2 |
| 17 | Activity feed linking to diffs | S | P1 |
| 18 | Shareable deep links for every view | S | P0 |
| 19 | One-click self-update with the changelog, a backup first and automatic rollback | M | P2 |
| 20 | Component pickers that default to "Recommended" with a one-line explanation | S | P1 |
| 21 | Bulk actions: restart, redeploy, move between projects, delete with typed confirmation | S | P2 |
| 22 | Export everything: a project to a file, the instance to a backup | M | P2 |
| 23 | Port-forward and database connect from the CLI | M | P2 |
| 24 | Sleeping and cold-start indicators on serverless services | S | P2 |
| 25 | ~~Mobile triage views~~ dropped (D30) | | |
| 26 | Import from Railway, then Heroku and CapRover (D20) | L each | P3 |
| 27 | Template update notifications | S | P3 |
| 28 | A status page for the instance | M | P3 |

The features adopted on top of this catalogue are in [17-adopted-features.md](17-adopted-features.md). Ideas that are not scheduled are in [16-feature-ideas.md](16-feature-ideas.md).

## First run

1. `curl -fsSL <install url> | sh` runs a preflight and prints a link with a **one-time setup token**.
2. **Your host**: detected capabilities as green, amber or red chips: KVM, cgroup v2, architecture, public address, ports 80 and 443, an existing Docker, firewall tools. A missing capability disables the components that need it and explains what to use instead.
3. **Reachability**: public address, Cloudflare Tunnel or Tailscale only, followed by a live DNS test.
4. **Storage and database**: SQLite and local storage by default, with a note that both can be changed later.
5. **Recovery key**: download it before continuing.
6. **Summary**: the chosen components as cards, with "Apply" and "Export as config".
7. **First project**: an empty canvas showing the deploy-from-anything box and three starter templates.

## Component administration

An app-store style page for admins:

- Installed, available and update-available tabs.
- Each card shows a health badge, version, capability badges and logs, and opens the configuration form rendered from the component's schema.
- "Test connection" runs before saving.
- Grants: who may use this instance, and whether it is the default for its kind.

Users only ever see component instances they have been granted, with the default pre-selected. Choosing a non-default component is one dropdown in the Advanced tab, never a wall of options.

## Empty states and errors

- Every empty screen says what belongs there and offers the one action that fills it.
- Every error says what happened, the likely cause, and a button for the fix when there is one ("port 3000 is not listening; the app logs show it bound to 8080: change the port").
- Every explanation of a component option links to its docs page.
