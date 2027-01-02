# Development, testing, install and release

## Developing on Windows 11

Kild runs on Linux only. The main developer works on Windows, so there are two loops.

**Loop 1: no Linux needed.** `kild dev` starts the server with fake components for every kind and an in-memory or SQLite store. The UI, the API, the variable engine, staged changes, the canvas and the assistant can all be built and tested natively on Windows. Vite runs on Windows with hot reload and proxies `/api`, the event stream and WebSockets to the server.

**Loop 2: real components in WSL2.**

- An Ubuntu distribution with systemd enabled and mirrored networking.
- The repository lives on the Linux filesystem, not under `/mnt/c`, where file watching and builds are very slow.
- The editor connects with its WSL remote mode.
- cgroup v2 is the default in WSL2. Nested virtualisation is on by default on Windows 11, so `/dev/kvm` should be available for microVM work. This has to be confirmed on the actual machine; a remote Linux box is the fallback for `c/microvm`.

Linux-only code in the agent sits behind build tags so the whole tree still compiles on Windows. `GOOS=linux CGO_ENABLED=0 go build` produces a Linux binary from Windows with no extra toolchain, which is why cgo is banned from the core.

Contributors on macOS use Lima for loop 2.

## Testing

| Layer | What | When |
|---|---|---|
| Unit | Variable engine, document diff and patch, permission checks, state machine transitions | Every commit |
| Conformance | Every component against its kind's golden scenarios, including "survive a restart with workloads running" | Every commit for first-party components |
| Integration | The real agent with containerd, BuildKit, nftables and the router on a Linux runner. KVM is available on hosted Linux runners for microVM tests | Every pull request |
| The web app as a whole | Bombadil uses it by itself, with demo data, and watches what always has to hold (below) | A short run with every change of `web/`, a long one every night, and in the background while you work |
| Upgrade | Install each previous release, create state, upgrade, verify, roll back | Before every release |
| Chaos | Kill the server and the agent at each step of a deployment; kill a component under load | Nightly |
| Security | The allowlist against a corpus of hostile Compose files; outbound-client tests against private addresses | Every pull request |

The conformance kit and the fake components are written in P0, before any real component, because every later piece is tested against them.

### Bombadil

[Bombadil](https://github.com/antithesishq/bombadil) clicks, types, drags and right-clicks through the web app at random, in demo mode (`?mock=1`), and looks after every step whether our **properties** hold: sentences that are always true, such as "Esc closes what is on top and changes nothing". Nobody writes down a path through the app, so it finds the ones nobody thought of. There is no Playwright for the web app.

| Command | What it does |
|---|---|
| `just bombadil` | One run on this checkout, with what is not committed (`--time 5m`, `--start /settings`) |
| `just bombadil-watch` | Goes on in the background on master, or on `--dir <checkout>`, and builds again when that changed |
| `just bombadil-status` | Whether it runs, and where to read what it found |
| `bun web/bombadil/run.ts again <name>` | Does the steps of one violation again: still there? |
| `just bombadil-stop` | Ends it. `--all` removes everything it had |

**Reading.** `.cache/bombadil/FOUND.txt` has one entry for each different violation: the property, what was wrong, the fewest steps that lead there, and its name. A single run writes the same to `.cache/bombadil/once/FOUND.txt`. Look first whether the property is true: then fix the app, and run `again` with the name. If it is wrong to ask for that, correct the property. Steps that are not shortened did not lead there every time, which mostly means that time matters (a request that was slow).

A fault that is known and not fixed yet stands in `web/bombadil/known.json`, with the beginning of its sentence and why it is there. It is still shown, and fails no run. Remove its line with the fix. `--show-only <properties>` does the same for whole properties. The short run in CI has it for those that depend on timing or still find older faults, so that it never fails by chance.

**Issues.** What the nightly run finds becomes issues with the label `bombadil`, one for each fault (`web/bombadil/issues.ts`), with the steps and the two commands that do them again. Seen again, the same issue says when and how often, without a message to anybody. Write `Fixes #12` in the commit that mends it. If it comes back, it is opened again, unless somebody closed it as not planned. One that was not seen for 14 days is closed. At most 20 new ones come from one run. The run itself is red only when it could not look.

**Writing.** `web/bombadil/everywhere.ts` holds what is true on every page; each area has a file of its own; `spec.ts` exports all, and what it does not export does not run. There are three kinds:

- `never(name, look)`: `look` runs after every step and says a sentence when something is wrong.
- `never(name, (w) => watch(w, name, ms, look))`: wrong only when it stays like that for so long, for what may be late.
- `check(name, when, run)`: an action that judges its own result. It does something, waits until the page is calm, compares, and returns a sentence or null. Put its `action` into `actions.ts`.

What makes one good:

- It comes from a rule (docs 12 and 18), not from how the code works today.
- It can fail. Break the app on purpose once and see that it says so, then undo that. One that cannot fail goes.
- The sentence names the page and the thing, because the same sentence is the same violation (numbers, ids and what is in brackets do not count).
- An action picks with the number it is given, never with `Math.random`: otherwise its steps cannot be repeated.
- `window.__kildMock` is the demo server: compare the screen with `server`, and make trouble with `drop()`, `resync()`, `crash()`, `fail(rate)` and `refresh()`. `?mockSeed=1` makes its ids, times and failures the same every time, and `?mockSetting=ui.motion.speed:2` begins with that setting.

Every limit is a setting: `bun web/bombadil/run.ts` lists them. On Windows it runs in a container of Docker Desktop with 2 CPUs and 3 GB, since there is no Bombadil for Windows; on Linux and macOS it needs nothing. What a browser shows with a real server behind it (the wizard, a real deployment, a shell) is not looked at by it.

### Which tests are worth having

A test earns its place where a mistake would be expensive and easy to make. The rule comes from every failure the project had until 2027-01-01, in CI and on the computers it is written on.

The tests that found something run several real parts together and then look at a state: what is stored, who may do it, what is left behind. They failed because of:

- two things at once, the order of events, or a clock that jumps
- a crash, a restart, or work that ended halfway
- rights, secrets, and large or hostile input from outside
- another system: Windows, a slower machine, another version of a database or a kernel
- two copies that different people change and that must agree

The ones that never found anything give a small function written-down inputs and compare its output, encode a value field by field, compare the words of a message, compare a list with its copy, or look at one early return. When such code changes, the test is changed along with it. They are not written any more, with one exception: a small table stays when it is the only guard of a border, such as where a redirect may lead, what a token may do, or how a name is quoted for a shell.

A test that has failed once is never deleted. A test that the build pages (30 to 36) name and that is not there any more went on 2027-01-01, by this rule.

## Install

- A one-line script detects the distribution and architecture, verifies the checksum and signature, installs one static binary, writes two services (server and agent) for the host's init system (systemd units, or OpenRC, runit or SysVinit services, D194), creates the data directory with correct ownership, and prints the setup link.
- **Docker is not required.** The installer does not install it.
- `.deb` and `.rpm` packages and an air-gapped tarball are also published.
- **Helper binaries are fetched when a component is enabled**, pinned by digest in a manifest signed with each release. Bundling everything would make a very large binary and force a core release for every runtime fix.
- **Requirements**: a 64-bit Linux with cgroup v2 and systemd, OpenRC, runit or SysVinit (D194), x86-64 or arm64. A riscv64 host is experimental (D378, tested under emulation only); riscv64 workloads on other hosts are covered by D12. Inside an unprivileged container or on a host without KVM, the installer disables the components that cannot work instead of failing.

## Upgrades

Upgrade failures are a recurring complaint about comparable tools, so this is designed early.

1. Verify the new release's signature.
2. Snapshot the system database.
3. Replace the binary, keeping the previous one.
4. Run migrations (expand only).
5. Health-check the new server. On failure, systemd rolls back to the previous binary, which still works because the schema change was additive.
6. Contract changes are applied in a later release once no rollback target needs the old shape.

- Workloads keep running throughout, because they are not children of the server or the agent.
- Release channels: stable, beta, nightly.
- Components upgrade independently, and the core supports the current and previous major of each contract.
- Remote nodes may lag one minor version behind the main node.
- The dashboard shows the changelog and a one-click update.

## Instance portability

- `kild admin export` writes the system database export, encrypted secrets and configuration to one archive. `kild admin import` restores it on a fresh host.
- An optional `instance.yaml` applied at boot manages instance configuration declaratively.
- Every setting has a `KILD_*` environment override.

## Release engineering

| Need | Tool |
|---|---|
| Binaries and packages | GoReleaser, on GitHub's runners (`release.yml`) |
| Distribution | A Cloudflare R2 bucket: `install.sh`, `<channel>.txt`, `v<version>/` (`scripts/publish-r2.sh`). Its URL is built into the binary as the updater's default; instances install patch releases by themselves (`update.auto`). Setup: `site/…/guides/releasing.mdx` |
| Signatures | cosign |
| Software bill of materials | syft |
| Changelog and versioning | release-please |
| Docs site | Astro Starlight, with `llms.txt` and Markdown page exports |

CI builds amd64 and arm64, runs the full test matrix, generates the API client and fails if it drifted, and runs `buf breaking` on every contract.

## Licence and contributions

- **GNU AGPL v3** for Kild itself: the server, the CLI, the web app and the built-in components (`LICENSE`, D5).
- **MIT** for what people put into their own programs: the SDKs (`sdk/`), the contract definitions (`proto/`, `wit/`) and the code generated from them (`gen/`).
- **DCO** sign-off on commits. No contributor licence agreement.
- The component boundary is RPC over a published contract, which makes it clear that third parties may write components under any licence.
- Register the name as a trademark early and publish a short trademark policy.
- crun is GPL and is always executed as a separate program, never linked. Components that wrap AGPL or source-available software (some storage and telemetry servers) run them as attached containers, never linked into the core.
- Licence decisions are stated once and kept. Changing terms later is what damaged trust in comparable projects.
- Bundled third-party assets: **Twemoji** graphics (jdecked/twemoji, CC-BY 4.0; code MIT) and **Emojibase** data (MIT), packed into the web app's emoji packs. Attribution: `web/src/assets/twemoji/NOTICE.md`.
