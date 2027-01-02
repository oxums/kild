<img src="assets/icon.png" width="64" height="64" alt="">

# Kild

Kild is a modular, self-hosted deployment platform in the style of Railway. Every subsystem (runtime, network, ingress, builds, storage, telemetry) is a swappable component behind a published contract, and several components of the same kind can run at once. It ships as one static Go binary with the web UI embedded, and runs on Linux.

## Install

On a 64-bit Linux host with systemd, OpenRC, runit or SysVinit:

```sh
curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | sh
```

It checks the host, verifies the signed release, sets up the services and prints a one-time setup link. Kild then keeps itself up to date: stable releases install automatically (patch releases by default, `update.auto`) once they have been out for 48 hours. Every option: [Install](site/src/content/docs/getting-started/install.mdx), [Updating](site/src/content/docs/guides/updating.mdx).

## CLI

The `kild` command is already on the server after the install above. To use it from another computer, download the same binary and sign in to your server.

Linux (amd64 or arm64):

```sh
v=$(curl -fsSL https://cdn.lu2000luk.com/kild/stable.txt)
arch=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
curl -fsSL "https://cdn.lu2000luk.com/kild/v$v/kild_${v}_linux_$arch.tar.gz" | tar -xz kild
mkdir -p ~/.local/bin && mv kild ~/.local/bin/   # make sure ~/.local/bin is on your PATH
```

Windows (amd64, PowerShell):

```powershell
$v = (irm https://cdn.lu2000luk.com/kild/stable.txt).Trim()
$dir = "$env:LOCALAPPDATA\Programs\kild"
irm "https://cdn.lu2000luk.com/kild/v$v/kild_${v}_windows_amd64.zip" -OutFile "$env:TEMP\kild.zip"
Expand-Archive "$env:TEMP\kild.zip" $dir -Force
[Environment]::SetEnvironmentVariable("Path", [Environment]::GetEnvironmentVariable("Path", "User") + ";$dir", "User")   # open a new terminal afterwards
```

Then sign in (it asks for your email and password and saves an API token; `kild context` lists and switches between several servers):

```sh
kild login https://kild.example.com
kild --help
```

Each release's checksums are in `https://cdn.lu2000luk.com/kild/v<version>/SHA256SUMS`. For the nightly build, read `nightly.txt` instead of `stable.txt`. The Windows build is the full binary and only runs the client commands; Kild itself runs on Linux.

## Quickstart (development)

You need [mise](https://mise.jdx.dev) and Git. On Windows, Git for Windows provides the `sh` that `just` uses.

```sh
mise install    # Go, Node, Bun, buf, just, golangci-lint, GoReleaser, codegen plugins (versions in mise.toml)
just setup      # web dependencies
just dev        # server with fake components + the Vite dev server; Ctrl+C stops both
```

`just` on its own lists every recipe. The ones you will use most:

| Recipe | What it does |
|---|---|
| `just dev` | Run `kild dev` and the web dev server together |
| `just gen` | Regenerate Go and TypeScript code from `proto/` and the web generators |
| `just test` | Go and web tests (`just test -run TestX ./core/...` passes Go flags through) |
| `just lint` / `just fmt` | Lint or format Go, protobuf and web |
| `just build` | Build `bin/kild` with the web bundle; `just build-linux arm64` cross-compiles |
| `just check` | Everything CI runs: lint, test, build, generated-code drift |
| `just release-snapshot` | Every release artifact into `dist/`, nothing published |

Linux-only parts (real containers, networking, microVMs) run in WSL2 or on a Linux box; see [docs/14-dev-release.md](docs/14-dev-release.md).

## Repository layout

| Path | What lives there |
|---|---|
| `cmd/kild/` | The single binary; each role (`server`, `agent`, `dev`, CLI) is a subcommand |
| `core/` | Server internals: config, domain, store, events, jobs, auth, API, live hub |
| `proto/kild/<kind>/v1/` | Protobuf contracts: live protocol and one package per component kind |
| `gen/` | Go code generated from `proto/` (do not edit; `just gen`) |
| `web/` | The UI: React, Vite, Bun. `web/src/gen/` is generated |
| `plugins/<kind>/<name>/` | First-party components, starting with fakes for every kind |
| `sdk/` | Component SDKs (Go first) |
| `test/` | Conformance kit and end-to-end tests |
| `scripts/` | Helpers behind the `just` recipes |
| `docs/` | The plan: decisions, architecture, roadmap |

## Documentation

- [Plan overview](docs/README.md)
- [Tech stack and toolchain](docs/02-tech-stack.md)
- [Architecture](docs/03-architecture.md)
- [Development, testing and release](docs/14-dev-release.md)
- [Roadmap](docs/15-roadmap.md)
- [UI design](docs/18-ui-design.md)

## Licence

Kild is free software under the [GNU Affero General Public License, version 3](LICENSE). What you put into your own programs is under the [MIT licence](sdk/LICENSE): the SDKs in `sdk/`, the contracts in `proto/` and `wit/`, and the code generated from them in `gen/`. Files from others keep their own licence, which stands beside them.
