# UI design

The owner's design for the dashboard, settled on 2026-12-12. [12-ui-ux.md](12-ui-ux.md) covers behaviour (staged changes, realtime model, catalogue); this file covers what the screens look like and what each control does. Where the two disagree, this file wins.

![Canvas](ui/canvas.png)

## Foundations

| Concern | Choice |
|---|---|
| Fonts | **Cal Sans** for the wordmark, the service name in the panel and node titles. **Inter** for body text, buttons and URLs. **JetBrains Mono** for machine text: build status lines, sizes, server chips, ids |
| Theme | Dark, light and high contrast, or match the system (P2b, D61; `ui.theme.mode`, per user). Every colour is a token (D29): themes only override tokens in `web/src/styles/themes.css`, never components. New code uses `bg-tint/…` for hover washes, `bg-scrim/…` for dialog backdrops, `text-on-accent` on filled accent or danger, and `--color-shadow` in shadows, never `white`, `black` or hex. Named palettes (`ui.theme.dark`, `ui.theme.light`, D191) and a colour tint for the Kild palette (`ui.theme.color`) live in `web/src/styles/palettes.css` and also only override tokens. Switch from Settings › Appearance, the "Theme…" picker or the palette ("Theme: …", ⇧⌥T cycles the appearance); themes stay out of right-click menus. The picker lists only the themes of the appearance on screen, none in high contrast. With System the list follows the system, and one button in its heading turns it to the other list; a link or search hit on `ui.theme.dark` or `ui.theme.light` opens that list. Shadows are `--k-shadow-*` variables that each theme sets; the `shadow-*` tokens in `@theme` only point at them, because Tailwind copies a token's value into the utility. On the canvas things lie flat: the edge separates cards, notes, the bar and the mini map from it, the shadow only hints. Crashed and staged cards show it in the colour of the edge, without a glow |
| Screens | Desktop only (D30). No mobile layout, no list-view fallback for phones |
| Metric colours | Network in: green. Network out: orange. RAM: purple. CPU: blue. Requests per second: yellow (`ui.color.requests`). Invocations: the invocations green. Used the same way in sparklines, the wire bubble, the metrics tab and the metrics page |
| State colours | Live or built: green. Building: purple. Crashed or failed: red. Old or inactive: grey. Selected: white |
| Loading | Every part has a placeholder with the size of what comes. A page or panel whose parts load by themselves arrives from the top down (`inOrder`, `web/src/ui/in-order.ts`): what follows a placeholder stays unseen until its place is known, at most `ui.feedback.order_wait` (2.5 s). What was seen, what has the keyboard and the place a link led to are never hidden. A part that shows nothing while it loads renders `<Hold />`; `<Skeleton fixed>` is for one whose content has exactly its size |
| Unshipped features | Shown, disabled, with a tooltip naming the phase that brings them (D31) |

## Top bar

- **Kild** wordmark on the left.
- A segmented pill with four entries: **Canvas** (icon and label when active), **Metrics**, **Sandboxes**, **Settings**. Sandboxes is disabled until P3.
- A combined selector on the right: **project** and **environment**, each a dropdown.
- Alt goes to all of it (D456): Alt+1 to 4 the entries, Alt+W and Alt+S the projects, Alt+D and Alt+A the environments, with a small list under the selector while you press; Alt+N the bell, Alt twice the assistant.

## Canvas

A rounded panel with a dotted grid, on Kild's own canvas engine (`web/src/canvas/engine`, D39). Input is Figma-style: wheel and two-finger scroll pan, Ctrl/⌘ + wheel and pinch zoom at the cursor, Space + drag and middle drag pan, drag on empty canvas draws a selection box; every binding is a `ui.canvas.input.*` setting.

### Service node

- Icon and name (Cal Sans) at the top left. Below it, above the status, the public URL once a domain is applied (D75): the first applied web domain (generated first, then custom; staged ones wait for Apply) as a link that opens a new tab, cut at the end with a plain ellipsis, the full URL in its tooltip. With more domains a `+N` chip follows; hovering, clicking or tabbing to it opens a popover with the others, each a link with its DNS status and a copy button. The line's height is always reserved, so nothing moves when a domain arrives. TCP and UDP ports are not shown (Settings › Networking lists them).
- A status line at the bottom left: a green dot and "Running", a purple spinner and "Building…", and so on.
- Four **sparklines** stacked on the right edge: the last **5 minutes** of network in, network out, RAM and CPU, top to bottom, in the metric colours. No axes, no labels. A function's card shows HTTP requests per second and invocations per second (every trigger) instead of network in and out, then RAM and CPU only when its workload reports them (process runners such as f/source); isolate runners (f/deno, f/workerd) have no workload of their own, so their cards draw just the two.
- **Selected** nodes get a thick white border.

### Volume attachment

A volume attached to a service is drawn as a footer tab under the node, not as a separate node: the volume name on the left and `used/size` on the right in JetBrains Mono (`228mb/3gb`, the size dimmed).

- **Up to 3 volumes per service** (`limits.service.volumes`, default 3; D46). Each attached volume is its own footer tab, stacked under the card in mount order, one row each (no side-by-side split: the name and `used/size` would not fit). The card grows by one row per tab, so the layout never shifts later: the height comes from the attachment list, not from loaded data.
- **Single-file attach** (file mounts, see "File mounts" in 17-adopted-features.md). A mounted file is a footer tab too: a file icon, the file name (`nginx.conf`) on the left, its size on the right, and a small `↻` mark when it has live reload. Files share the tab stack with volumes, volumes first. Past `ui.canvas.attach.max_tabs` rows (default 4) the rest collapse into one `+2 files` tab that opens the Config files tab.
- **Each tab is selectable on its own** (its own ring; the service ring excludes it) and opens its own panel: a volume opens the volume panel, a file opens the file editor with variable completion and the rendered preview.
- **Attaching**: drop a volume card onto a service (the service rings and lifts while it accepts the drop), the node's context menu (Attach volume…: an unattached volume or a new one; Mount file… arrives in P2), or the Volume entry of the add picker with "Attach to". A service at the limit shows the action disabled with the reason. Detach and delete always confirm; delete asks to type the name when the volume holds data.
- **Volume panel**: name, editable mount path (Enter saves, Esc cancels), a usage bar, grow-only resize (sizes from `ui.add.volume_sizes`), Detach and Delete. Browse files and Snapshot show disabled until P2. Fix permissions… (D71) sits above Detach; its tip names the owner it would use. A crash that says "permission denied" on a volume gets the same button in its deployment sheet.
- **Rules**: each mount path is unique in the service, and a file cannot sit inside a volume's mount path unless it uses the volume's `subPath`. Several volumes still mean single replica (D46 does not change the single-writer rule). `KILD_VOLUMES` lists all of them.

### Wires

- **Wires are derived, never drawn by hand (D42).** A wire appears when one service references another in a variable (`${{ Redis.REDIS_URL }}`), and when the two are seen talking on the network. A traffic-only wire is dashed and disappears after `net.wires.traffic_ttl` (default 4 h) without traffic. There are no connection handles and no drag-to-connect.
- New wires drop in with the rope physics; a wire whose last source went fades out (`ui.canvas.wire.fade`) instead of vanishing. Its colour fades from one end to the other.
- **Bouncy physics**: wires behave like slack ropes on a spring simulation. They sag, swing when a node is dragged and settle.
- **Colour**: each end takes its service's brand colour (from the icon: dominant emoji colour, a curated logo table, or the user's override), fading into the other's. `ui.canvas.wire.colour_mode` = `neutral` makes every wire calm grey.
- **Hover**: the cursor is replaced by a bubble showing live network values, refreshed every second: `← 5mb/s  2mb/s ↗`. The values are relative to the **endpoint nearest the cursor**: orange is traffic out of that service, green traffic into it, and each arrow points at the service receiving that flow. The bubble follows the cursor along the wire with smoothed, animated movement, not a jump per mouse event, and switches ends just past the middle (with hysteresis). A caption under the values says why the wire exists: "References REDIS_URL", "Traffic, last 2 min ago", or both.

![Wire hover bubble](ui/wire-hover.png)

The bubble needs per-pair traffic counters (bytes from A to B), not per-service totals. `net/bridge` keeps a counter per wire; see the P1 observability work in [15-roadmap.md](15-roadmap.md).

### Notes (P2b)

Markdown sticky notes (D61): **N** or the canvas menu adds one where you right-clicked and starts editing; double-click or Enter edits, Escape or ⌘Enter finishes. Headings, lists, `- [ ]` checklists (clickable), bold, italic, code and links render. Colours come from the theme's note palette (`--color-note-*`). Notes are selected, dragged, nudged and grouped with services exactly like cards; the corner handle resizes (Shift keeps the shape). The note menu: Edit, Copy text, Duplicate, Colour, Delete (notes with text ask first; every delete can be undone). Notes belong to the project, like positions, and update live for everyone looking.

### Groups

A group (D152) is a folder in its colour behind its cards: a tab with the name, one dot per service in its state, and the arrow that closes it; below it the body. There are no lines. Every state is a stronger fill, and the opacity is worked out per colour (OKLab distance from the canvas, `evenFill`), so orange and violet look equally strong.

`ui.canvas.group.padding` (12) is kept on every side, below the tab too. The corners follow from the cards: the tab has a card's own radius (16), the body that radius plus the padding (28), so both curves run in parallel; the bend from tab to body is 10, with a straight piece between the two. Measures live in one place, `FOLDER` in `groups-geom.ts`, and follow the roundness setting. Edges snap so that the cards in a group stand on the same grid as the cards beside it.

The frame closes in by itself: an edge that is too tight moves out, unless a card or box from outside would come to lie in it, and one that is too loose by `ui.canvas.group.hug` px or less closes in. A larger distance is meant as room and stays. A card belongs to an open group when its centre is inside, and so does a smaller group. Moving a card or a group stores the frames as they are seen, in the same undo step; until then the stored box decides who belongs. Frames wait while something is dragged and move together with cards that fly back on undo.

| State | Look |
|---|---|
| Hover | the fill a step stronger (`hover_opacity`) |
| Selected, or resized | the strongest fill (`active_opacity`); a ring only for the keyboard |
| A card dragged over it | the strongest fill and a small swell, before it is dropped; the middle of what is dragged decides |
| Empty (no card and no group inside) | "Drag services here" |
| Zoomed out | the tab keeps its size on the screen up to `title_grow` times, as long as it has room on the folder; its corners stay and its straight side grows |
| Closed | a small folder with a tile per service and its state; the cards fly in |

**Closed groups.** The arrow, Enter on the focused group, ⇧F, a double-click on a closed one, or the menu. Closing is stored for everybody and is one undo step, like every step here. A closed group names what it holds, because by place it would take in whatever is put down where its cards were. It stays where it is and carries its hidden cards when it is moved; a card dropped on it goes in at a free place. Connections of hidden services end at the folder. Opening gives the cards their places back and moves aside what stands there by now; a card that only reaches over the edge stays. Opening an environment never shows cards that then vanish: the canvas waits for the groups.

The menu starts with what is used most: Close or Open, Deploy all, Stop all (asks first). Deploy all applies the staged changes of these services and their volumes only, then redeploys the rest; when that fails, or the answer to a delete in it is no, nothing is deployed. On the minimap a group is a patch in its colour, in the export the same folder; a closed one shows the names of what is in it.

### Card icons

The security shield and the right-sizing gauge have a menu of their own (right-click, ⇧F10): open the findings or the suggestion, Hide on this service, Hide on all services (D451). They come back through Undo, the service's menu › Card icons, the palette, or `ui.canvas.icons.*` in Settings. The findings themselves stay where they are.

### Architecture export (P2b)

⇧⌘E, the palette or the canvas menu: PNG, SVG, Mermaid or JSON with a live preview; theme (current or fixed), notes, ports and URLs, volumes, private wires, the public entry (Internet → public services), background, dot grid, PNG scale and "only the selection". Choices are `ui.export.*` settings, so they are remembered.

The picture is made for a README (D452): cards with icon, name, addresses and volumes but no state, groups as the folders they are on the canvas, and right-angled wires that go around the cards. Its size is what is drawn plus `ui.export.padding`; nothing is ever cropped, in the preview neither. Fonts and icons are inside the SVG.

### Floating canvas bar

A pill at the bottom centre of the canvas holds, left to right:

- **+ Add**: opens the deploy-from-anything box (repo URL, image, Compose, `docker run`, dropped folder), templates and databases.
- **Zoom out, zoom in, reset view** (fit everything).
- **Staged changes**, only when there are some: `N changes · Review · Deploy`.

### Context menus

Every surface has a **custom, compact context menu** (D32). The browser's menu is never shown, text fields included (they get cut, copy, paste, select all). Menus are dense: small rows, a shortcut hint on the right, separators between groups, submenus for long lists. An entry for an unavailable action is disabled with the reason, never hidden. Each entry calls the same typed operation as the command palette.

| Surface | Entries (at least) |
|---|---|
| Empty canvas | Add service (its picker has everything else that can be added), Paste, Select all, Auto-layout, Zoom to fit, Reset view, Add note (P2b), Export architecture (P2b) |
| Service node | Open URL first when there is an applied domain (a submenu with one row per domain when there are several, O opens the first; D75), Open, Rename, Change icon, Copy (URL, a submenu with several domains; internal hostname, id), Redeploy, Restart, Rollback, Deployments, Variables, Metrics, Shell (P2), Duplicate, Copy to environment, Attach volume…, Mount file… (P2), Card icons (Security, Right-sizing; D451), Settings, Delete |
| Several nodes | Redeploy all, Restart all, Group, Copy, Copy to environment, Delete |
| Wire | Show references (opens the Variables tab filtered to them), Show traffic |
| Volume tab | Open, Browse files (P2), Snapshot (P2), Resize, Change mount path, Fix permissions… (P2b, D71: confirms, owner editable), Copy (name, mount path, id), Detach, Delete |
| File tab | Edit, Change path, Copy content, Download, Detach, Delete |
| Deployment card | Open, Build logs, Runtime logs, Redeploy, Rollback to this, Abort, Copy commit SHA, Open commit on GitHub, Diff with live |
| Variable row | Copy name, Copy value, Reveal, Reference, Seal, Delete |
| Panel header | Rename, Change icon, Copy id, Open URL |
| GPU (Nodes, a service's Settings and Metrics; D381) | Show service, Open its metrics, Change its GPU…, Copy ID, Take out of use… or Use it again |
| Service that runs a model server | Also **Use as Kild's assistant…** first, for admins (D381) |
| Log line | Copy line, Copy timestamp, Only this level, Show from here, Show until here, Search for selection, Wrap long lines, Timestamps, Line numbers, Copy as text, Download .log, Copy link to this view, Upload to a paste service |
| Service, volume, environment, project, variable, function file, chart, query result, dashboard, trace, error, monitor, workflow and its runs | Also **Mention to agent** (D453), one entry with one icon from `mentionItem` (`web/src/assistant/mention-menu.ts`); disabled with the reason while the assistant is off |

## Service panel

Opens on the right when a node is selected.

- **Address**: `?sel=` is the open resource, `tab=` its tab and `sub=` the tab inside that one (Data: `availability`, Code: `logs`), so a reload, Back and a copied link show the same (`web/src/app/sub-tab.ts`). Each resource keeps its own while the app is open.
- **Header**: the service icon and name. **Click either to edit**: the name becomes an input, the icon opens the icon picker.
- **Tabs** (icons, in this order): **Deployments**, **Variables** (✱), **Metrics**, **Shell**, **Settings**. Shell is a web terminal (wterm, D45) into the running container and is disabled until P2 (D34).

### Deployments tab

- One card per deployment: the commit or PR title, a status line in JetBrains Mono (`Built in 45s`, `(15s) Building...`, `Build crashed in 30s`), a chip naming the node it runs on (`server-1`), and an arrow that opens the deployment page.
- The card's border follows the state colours: green live, purple building, red crashed, grey old.
- A **divider** splits active deployments (live and in progress, above) from history (failed and old, below). History is collapsible.

### Deployment page

Opened by a card's arrow. Build logs, runtime logs, and the diff against the previous deployment (commits, config, variables, image digest, components used). **Runtime logs live here**, not in the panel. Rollback, redeploy, restart and abort are on the page.

While the deployment pulls its image, a **pull card** sits under the deploy logs (D83): the image, one bar with bytes, %, speed and time left (a sweeping bar while the registry has not named the sizes), then "Extracting…", and a disclosure with one tiny bar per layer (Waiting, Downloading, Verifying, Extracting, Done, Already here). It folds away with a spring `ui.pull.linger` after a success and stays on failure with what to do. The canvas card and the deployment card read "Pulling 42%" meanwhile.

### Log views

Every log (build and runtime logs today, the log explorer later) is the one shared `LogView` (`web/src/logs`), so they all behave the same:

- **One toolbar row**: a search field with VS Code's toggles (Aa match case, `.*` regex, a funnel for "only matching lines" instead of highlighting in place), the match count `3 / 41` (an invalid regex says so there, never throws), previous/next, then icon buttons for **levels**, **time** and **share**. ⌘F / Ctrl+F focuses the search while the view has focus, Enter / Shift+Enter (or ⌘G / ⇧⌘G) move between matches, Esc clears, Alt+C and Alt+R flip the toggles.
- **Levels**: error, warn, info, debug, as chips with counts, plus "Errors only" and "Errors and warnings". A line's level comes from a JSON or logfmt level field, else an exception or a level word (`ERROR`, `[warn]`, `info:`), else plain stderr counts as `ui.logs.stderr_level` (error) and the rest as info. The server uses the same rules.
- **Time**: presets (`ui.logs.time_presets`: last 5m, 15m, 1h, 24h), This deployment, or a custom from/to. Clicking a line's time shows from there.
- **Active filters** show as removable chips under the toolbar. Filters are per view, survive tab switches, and are in the URL (`?dep=…&logs=…`), so a copied link reopens the same view.
- **Share**: Copy as text, Download .log, Copy link to this view, and Upload to paste.rs, Pastebin or shockbin. Uploads go through the server (`POST /v1/resources/{id}/logs/share`), always after a confirmation that shows the line count, size, service and expiry, with **Redact secrets** on by default (the environment's secret variable values and common token patterns). The link is copied and shown with an Open button. Services, addresses, size limits, Pastebin's key, expiry and visibility, and the upload rate limit are `logs.share.*` settings.
- **Long logs** stay fast: the list is virtualised, filtering is debounced (`ui.logs.search_debounce`) and deferred so typing never waits, and scrolling to the top asks the server for older matching lines. The same filters are on the API: `GET /v1/resources/{id}/logs` and the filtered stream `GET /v1/resources/{id}/logs/stream` take `q`, `regex`, `case`, `levels`, `since`, `until`, `deploymentId` and `streams`.

### Variables tab

The variable editor from [11-platform-core.md](11-platform-core.md): table and raw views, reference autocomplete, shared, sealed and suggested variables, the platform `KILD_` variables with a Reference button.

### Metrics tab

The service's CPU, RAM, network in and out and disk over a chosen range, in uPlot, in the metric colours. A service with GPUs has two more, how busy they are and their memory, with a list of its GPUs above (`web/src/gpu`, D381). The first always ends at 100 %, so a quiet card looks quiet.

### GPUs (D381)

Where no machine has one, only the row **GPU** in a service's settings and the switch in Settings mention them.

- **Settings, Resources, GPU**: a stepper from 0, and above 0 a picker with **Any GPU** and the models the machines have, each with how many are free. Under it one line says what would happen: which replicas wait, whether each deployment has a gap. Where GPUs are not allowed the line says who can change that, and an admin gets the button.
- **Waiting** is a state of its own, **Waits for a GPU**, on the canvas card, the deployment's card and its page. The reason is on the page only.
- **Settings, Nodes**: each machine has one chip with how many are free. It opens the list: one line per GPU with who has it, how busy it is, memory and temperature, and the last hour as columns. Six looks, each with a word: Free, In use, Not used, Reserved, Not working, Out of use. Colour is never the only sign.
- A fifth small line on the canvas card shows a GPU's use. There is no icon for it (D451: few of them).

## Metrics page

The top-bar **Metrics** entry: project-wide charts for the selected environment and the log explorer across all services.

## Workflows

A section of Metrics beside Errors, `G W`, and a tab in the panel of a service (D380). `web/src/workflows`.

- **Cards**: one per workflow, with its counts and its last runs as squares. A square's shape says its state too, never the colour alone.
- **The list of runs holds still** while the pointer or the focus is in it, or it is scrolled. What came meanwhile waits behind "3 new".
- **A run** is a sheet with one row per step and a shared axis of time. Rows have one height and are only ever added below. The axis grows in round steps. Long waits are drawn short (D477).
- **The step that failed is open from the start**, and its error is said once, however many tries it had.
- **The main action comes first** and is the one that helps now: Retry, Continue, Run again or Pause. Whatever ends, repeats or moves a run asks first, and says which finished steps happen again.
- **Notices stand below the lists**, so that one that comes or goes moves no row.

## Coding page

The tasks on the left, the open one on the right (D457). `web/src/coding`.

- **One column** (`ui.coding.width`). What was asked stands on the right in a bubble, the answer is plain text over the whole width, and between them is the work: a line for each step with its icon, verb and target, which opens to the output or the change. While the agent works the newest steps are in view; once it has answered they fold into "Worked for 48s".
- **The message field** ends the column, as one raised surface without a rule above it. It grows with the text. Its one button stops the agent while nothing is typed, and with the first letter it sends. Beside it stand the keys that count now. While the agent works, light runs along its edge.
- **Behind its upper edge** lies what the next click may be about: messages that the agent has not read, the files that changed, Open pull request.
- **What is said while the agent works steers it.** Nobody chooses a mode: Enter sends, and the message stands behind the edge until the agent reads it "at its next step". Then its row closes and it springs in as a bubble where the agent read it, between the steps. The steps before it stay open until the answer is there, and the time runs on. Ctrl or Cmd with Enter stops the agent for it.
- **A question is part of the work** (D386): a card where the command stands that needed the host, with a line for each host and Don't allow and Allow at its end. The command is only repeated when it does not stand right above. Always for this project is behind the arrow beside Allow, for who may do it. Answered, the card folds into one line as the steps do: "Allowed repo.example.com by Ada". It takes no click in its first half second (`ui.coding.answer_delay`), since it comes while somebody types, and the keys count only on the card: Arrow up in the empty field goes there, Enter allows, Esc does not. The time that a person took is not counted as work.
- **An automatic answer is one line, with its reason behind it and its undo in it** (D387). While the model decides, the line says "Checking docs.example.com", with the spinner of a model that thinks, and the state stays Working: nobody is called for something that solves itself. A click opens the question for who wants to be faster. A yes stays one line, "Allowed docs.example.com by claude-haiku-4-5". Behind it are the model's words in quotes, the command and **Take back**. What the model leaves to a person becomes the card, with its doubt below the host. In Settings the provider, the model and its text are rows that appear once `coding.access.mode` is `model` (guidelines 9 and 11 for human-AI interaction: efficient correction, and why the system did what it did).
- **A question that ends by itself says when** (D486): "Until 14:32" at the right of its title, a time and no countdown, since nothing that moves should hurry a decision about a border. On the Automations page the run says **Needs your OK**, with the globe of the question and a diamond that breathes among the dots of the last runs, and the line under the automation says "A run needs your OK." The card itself stands in the run's transcript, so there is one place to answer. A change that waits keeps the hand and "Waits for you": that one is read, this one is answered.
- **In its place** a task that works alone or is over has a card of the same height, so nothing jumps.
- **Under the last answer** one line says what happens now: the trace spinner while a sandbox starts or wakes, the stencil with "Thinking" and the time while the agent works, and a hint when it was quiet for too long.
- **Esc stops the agent** from anywhere in the conversation, in the field while nothing is typed.
- **Nobody loses words**: a draft stays with its task, a message that does not arrive goes back into the field, and when a task is over, what was not read stands there as "not sent". Start again takes all of it along.

## Icon picker

A Notion-style popover, opened from a service's icon.

![Reference: the picker the owner built for kalm](ui/icon-picker-reference.png)

- **Tabs**: Emoji, Icons, Logos, Upload, and Remove on the right.
- A filter box, a random button, a skin-tone button, a Recent row, grouped results, and a category bar along the bottom.
- **Sources**:
  - **Emoji**: Twemoji.
  - **Icons**: Lucide.
  - **Logos**: SVGL. A new service gets a logo detected from its image or framework (Redis, Postgres, Next.js…), which the user can change.
  - **Upload**: an image file, stored by Kild.
- **Packing**: Twemoji is shipped the way the owner's kalm project does it: one gzipped binary pack per emoji group (`KTW1` format, varint path data, a shared colour table), fetched the first time an emoji from that group is shown and preloaded in the background one at a time, unzipped with `DecompressionStream("gzip")` and expanded to SVG blob URLs on first draw. The emoji list ships as a `KEL1` pack. Lucide and SVGL are packed the same way as kalm's `icons.bin`. All packs are built at release time and embedded in the binary, so the picker works with no internet access.
  - Reference implementation: `kalm/interfaces/shared/tools/pack_twemoji.mjs`, `TWEMOJI_PACK.md`, `ICON_PACK.md`, and the reader in `kalm/interfaces/web/app/lib/eventLook.ts` (`parseTwemojiPack`, `expandTwemoji`, `parseIconPack`), with its round-trip test `twemoji.test.ts`.
  - Built (emoji): `web/tools/twemoji/pack.ts` (`bun run gen:twemoji`), format and Kild's changes to it (keywords in `KEL1`, `defs`/`clipPath` shapes) in `web/tools/twemoji/PACKS.md`; packs in `web/src/assets/twemoji/`, reader `web/src/panel/emoji.ts`, drawn by `web/src/panel/Twemoji.tsx` everywhere an emoji shows. Settings `ui.emoji.preload`, `ui.emoji.preload_delay`, `ui.emoji.fade_in`.
- The icon is stored on the resource as `{kind: emoji|lucide|svgl|upload, value}`.

## Setting links

Every setting has one address and every mention of it is a way to change it (D68).

| Link | Opens |
|---|---|
| `/settings#ui.motion.speed` | Settings at that row: its group in the sidebar, Advanced expanded if needed, a search that hides it cleared, scrolled to the middle (instantly with reduced motion), keyboard on its control, an accent ring and tint that fade over `ui.settings.highlight_duration` plus a small spring pop. Back, forward and reload repeat it |
| `/settings?scope=project:prj_1#router.maintenance.allow_team` | The same, editing at that scope (`instance`, or `workspace`/`project`/`environment` with an id). The list shows only settings allowed there; a chip says where changes go and clears the scope |
| `/settings#cmp_docker:socket` or `/settings#c/container:socket` | Forwards to `/components/cmp_docker#socket`: the component page with Configure open, the field's section and Advanced open, the field lit up. The component name picks its default instance |
| `/settings?q=…` | A search, as before |

- **Search by key**: a key typed or pasted whole (also with VS Code's `@id:`, quotes, backticks or a trailing full stop) ranks first, its group leads and its row lights up; Enter moves the keyboard to it. Part of a key (`progress_interval`) or a prefix (`router.maintenance.`) matches too. Component fields are searchable by key, title, instance name or component (`c/container`).
- **`SettingLink`** (`web/src/settings/SettingLink.tsx`): the key in mono with a dotted underline; hover shows title, current value, where it comes from and the description; click opens the link; context menu: Open setting, Copy key, Copy link, Reset to default… (confirmed). `SettingText` turns known keys in any text into links by matching the loaded definitions. Used in toasts, confirmations, empty states, field hints and errors, `ErrorNote`, problem cards, doctor checks and fixes, schema form hints, router errors.
- **Copy link** in a row's context menu copies the hash form. The command palette's setting results open the hash link.
- **Components** in Settings lists every mounted instance (status dot, name, kind, component); a row opens Configure on the component page rather than embedding the form, which keeps the lifecycle, Test connection and the "reconfigure while in use" confirmation in one place.
- **Server** settings (admins) follow the dashboard's own in the sidebar, grouped by their first key segment, and are written at the instance scope.

## Phasing

| Phase | UI work |
|---|---|
| P0 | Tokens and fonts; top bar; canvas with fake components; service node with sparklines from fake telemetry; volume tab; wire physics and hover bubble; floating bar; context-menu system; service panel skeleton; command palette |
| P1 | Real data in every node and wire; Deployments, Variables, Metrics and Settings tabs; deployment page; Metrics page with the basic log explorer; icon picker; deploy-from-anything box; setup wizard; doctor page |
| P2 | Shell tab enabled; volume file browser and snapshots in the volume menu |
| P2b | Light and high-contrast themes; canvas notes; architecture export |
| P3 | Sandboxes tab enabled |
