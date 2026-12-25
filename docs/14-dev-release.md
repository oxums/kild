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
| End to end | Playwright against a real instance: install, wizard, deploy, redeploy, rollback | Every pull request, on the golden path |
| Upgrade | Install each previous release, create state, upgrade, verify, roll back | Before every release |
| Chaos | Kill the server and the agent at each step of a deployment; kill a component under load | Nightly |
| Security | The allowlist against a corpus of hostile Compose files; outbound-client tests against private addresses | Every pull request |

The conformance kit and the fake components are written in P0, before any real component, because every later piece is tested against them.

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
| Binaries and packages | GoReleaser, on Blacksmith runners (`release.yml`; CI stays on GitHub-hosted runners) |
| Distribution | A Cloudflare R2 bucket: `install.sh`, `<channel>.txt`, `v<version>/` (`scripts/publish-r2.sh`). Its URL is built into the binary as the updater's default; instances install patch releases by themselves (`update.auto`). Setup: `site/…/guides/releasing.mdx` |
| Signatures | cosign |
| Software bill of materials | syft |
| Changelog and versioning | release-please |
| Docs site | Astro Starlight, with `llms.txt` and Markdown page exports |

CI builds amd64 and arm64, runs the full test matrix, generates the API client and fails if it drifted, and runs `buf breaking` on every contract.

## Licence and contributions

- **Apache-2.0** for the core, the SDKs and the contract definitions (D5).
- **DCO** sign-off on commits. No contributor licence agreement.
- The component boundary is RPC over a published contract, which makes it clear that third parties may write components under any licence.
- Register the name as a trademark early and publish a short trademark policy.
- crun is GPL and is always executed as a separate program, never linked. Components that wrap AGPL or source-available software (some storage and telemetry servers) run them as attached containers, never linked into the core.
- Licence decisions are stated once and kept. Changing terms later is what damaged trust in comparable projects.
- Bundled third-party assets: **Twemoji** graphics (jdecked/twemoji, CC-BY 4.0; code MIT) and **Emojibase** data (MIT), packed into the web app's emoji packs. Attribution: `web/src/assets/twemoji/NOTICE.md`.
