# Kild task runner. Run `just` to list recipes, `just <recipe>` to run one.
#
# Shell: every recipe is POSIX shell. On Linux that is bash; on Windows it is the
# `sh` that ships with Git for Windows (always installed with Git, also on GitHub's
# Windows runners). We call `sh`, not `bash`, on Windows because `bash` on PATH can
# be WSL's bash.exe, which runs in a different OS. One recipe body for both systems.
#
# Variables: override any of them per call (`just bin_dir=out build`) or with the
# environment variable named next to it, or put them in a `.env` file (git-ignored).

set shell := ["bash", "-euo", "pipefail", "-c"]
set windows-shell := ["sh", "-euo", "pipefail", "-c"]
set dotenv-load

# Where binaries go (env KILD_BIN_DIR)
bin_dir := env("KILD_BIN_DIR", "bin")

# The web app (Vite + Bun), built by agent U
web_dir := "web"

# Generated files and directories (checked by check-drift; add new generator outputs here)
gen_paths := "gen " + web_dir / "src/gen " + web_dir / "src/settings/defs.gen.ts " + web_dir / "src/settings/server-defs.gen.ts" + " sdk/ts/src/gen sdk/rust/kild.binpb sdk/python/src/kild_component/gen tools/kild-init/guest.binpb"

# Branch that contract changes are compared against (env KILD_BASE_REF)
base_ref := env("KILD_BASE_REF", "origin/master")

exe := if os_family() == "windows" { ".exe" } else { "" }

# The core is one static binary: no cgo anywhere (test-race turns it on for itself).
export CGO_ENABLED := env("CGO_ENABLED", "0")

[private]
default:
    @just --list --unsorted

# ─── setup ────────────────────────────────────────────────────────────────────

# Install the pinned tools from mise.toml, then web dependencies
[group('setup')]
setup: && web-install
    mise install
    @echo "✓ tools installed. Next: just dev"

# Show which tool versions are active and whether any are missing
[group('setup')]
doctor:
    mise ls --current
    @command -v sh >/dev/null && echo "✓ sh: $(command -v sh)"

# ─── develop ──────────────────────────────────────────────────────────────────

# Run `kild dev` (fake components) and the Vite dev server together; Ctrl+C stops both
[group('develop')]
dev *args:
    sh scripts/dev.sh "{{ bin_dir }}" {{ args }}

# Kild with its real components (containerd, BuildKit, registry, Caddy) to try the product: builds the
# dashboard and a Linux kild, installs it into WSL (or this Linux machine) as its own systemd units.
# Actions: up (default) | status | logs | stop | start | uninstall. Reruns upgrade in place and keep data.
[group('develop')]
dev-real action="up":
    bash scripts/dev-real.sh {{ action }}

# Run only the Vite dev server
[group('develop')]
web: _web-deps (_web "run" "dev")

# ─── codegen ──────────────────────────────────────────────────────────────────

# Regenerate all code: Go and TS from proto/, then the web app's own generators
[group('codegen')]
gen: gen-proto gen-web

# Generate Go and TS from proto/ with buf (buf.gen.yaml; the TS plugin lives in web/node_modules), then the Rust and Python SDKs' contracts (sdk/gen)
[group('codegen')]
gen-proto: _web-deps
    buf generate
    buf build --as-file-descriptor-set --path proto/kild/guest/v1 -o tools/kild-init/guest.binpb
    go run ./sdk/gen
    cp sdk/LICENSE gen/LICENSE

# HOOK for TS generators (settings defs, and the API client agent C adds): chain them into
# the `gen` script of web/package.json. This recipe runs that script, so nothing here changes.
# Run the web app's generators (web/package.json script `gen`)
[group('codegen')]
gen-web: _web-deps (_web "run" "--if-present" "gen")

# Sandbox API clients in sdk/clients (TypeScript and Python, D90) from the OpenAPI document `gen` writes; needs uv
[group('codegen')]
gen-sdk: _web-deps
    go run ./sdk/clients/gen
    cd {{ web_dir }}/tools/api-client && ./node_modules/.bin/openapi-ts -i ../../../sdk/clients/openapi.json -o ../../../sdk/clients/typescript/src/gen -c @hey-api/client-fetch -p @hey-api/typescript @hey-api/sdk --no-log-file
    uvx --from "openapi-python-client==0.28.*" openapi-python-client generate --path sdk/clients/openapi.json --output-path sdk/clients/python --overwrite --config sdk/clients/python-config.yaml

# Regenerate and fail if any generated file changed (contracts edited without `just gen`)
[group('codegen')]
check-drift:
    sh scripts/check-drift.sh {{ gen_paths }}

# ─── build ────────────────────────────────────────────────────────────────────

# Build kild for this machine into bin/ (web bundle first, when web/ exists)
[group('build')]
build: web-build kild-fx kild-folders build-go

# Compile every Go package and build bin/kild, without touching the web bundle
[group('build')]
build-go:
    go build ./...
    go build -trimpath -o "{{ bin_dir }}/kild{{ exe }}" ./cmd/kild
    # kild-shim hosts native-library components (D99); kild finds it next to its own binary
    go build -trimpath -o "{{ bin_dir }}/kild-shim{{ exe }}" ./cmd/kild-shim
    @echo "✓ built {{ bin_dir }}/kild{{ exe }}"

# Cross-compile a static Linux binary: `just build-linux` or `just build-linux arm64`
[group('build')]
build-linux arch="amd64": web-build kild-fx kild-folders
    GOOS=linux GOARCH={{ arch }} go build -trimpath -o "{{ bin_dir }}/kild-linux-{{ arch }}" ./cmd/kild
    GOOS=linux GOARCH={{ arch }} go build -trimpath -o "{{ bin_dir }}/kild-shim-linux-{{ arch }}" ./cmd/kild-shim
    @echo "✓ built {{ bin_dir }}/kild-linux-{{ arch }}"

# Build kild-fx, which runs fx in coding sandboxes, into core/coding/fxbin, which kild embeds (D457)
[group('build')]
kild-fx:
    sh scripts/build-kild-fx.sh

# Build kild-folders, which fills the cache folders of builds, into plugins/builder/internal/bk/foldersbin, which kild embeds (D470)
[group('build')]
kild-folders:
    sh scripts/build-kild-folders.sh

# Compile and vet Kild for riscv64 (experimental, D378), and build bin/kild-linux-riscv64 without the web bundle
[group('build')]
build-riscv64:
    CGO_ENABLED=0 GOOS=linux GOARCH=riscv64 go build ./...
    CGO_ENABLED=0 GOOS=linux GOARCH=riscv64 go build -trimpath -o "{{ bin_dir }}/kild-linux-riscv64" ./cmd/kild
    CGO_ENABLED=0 GOOS=linux GOARCH=riscv64 go build -tags usercli -o "{{ bin_dir }}/kild-cli-linux-riscv64" ./cmd/kild
    CGO_ENABLED=0 GOOS=linux GOARCH=riscv64 go vet ./...

# Build the web bundle (web/ `build` script); the Go embed package serves it
[group('build')]
web-build: _web-deps (_web "run" "--if-present" "build")

# Build the Kild Functions VS Code extension (extensions/kild-functions) into core/fneditor/ext, which kild embeds (D122)
[group('build')]
vscode-ext:
    sh scripts/build-vscode-ext.sh

# Build every release artifact locally into dist/ (unsigned, nothing published)
[group('build')]
release-snapshot:
    # Named, because a tag of one of Kild's parts (riscv64-helpers-v1) on this very commit would be taken for its version.
    GORELEASER_CURRENT_TAG="$(git describe --tags --abbrev=0 --match 'v[0-9]*' || true)" goreleaser release --snapshot --clean --skip=sign

# Remove build output (bin/, dist/, web/dist/). Keeps dev data; see clean-dev-data
[group('build')]
clean:
    rm -rf "{{ bin_dir }}" dist "{{ web_dir }}/dist"
    @echo "✓ cleaned"

# Delete the local dev instance's data (.kild-dev/): database, logs, everything
[group('build')]
[confirm("Delete .kild-dev/ (all local dev data)? [y/N]")]
clean-dev-data:
    rm -rf .kild-dev
    @echo "✓ dev data deleted"

# ─── test ─────────────────────────────────────────────────────────────────────

# Run Go and web tests. Go args pass through: `just test -run TestX ./core/...`
[group('test')]
test *args="./...": (test-go args) test-web

# Run Go tests only
[group('test')]
test-go *args="./...":
    go test {{ args }}

# Run Go tests with the race detector (needs cgo: a C compiler; CI runs it on Linux)
[group('test')]
test-race *args="./...":
    CGO_ENABLED=1 go test -race {{ args }}

# go: tests as riscv64 programs. helpers: every program Kild downloads. installer: install.sh in a container (Docker).
# Run Kild as riscv64 programs, natively or under QEMU (Linux): `just test-riscv64 go`, `helpers` or `installer`
[group('test')]
test-riscv64 part *args:
    bash scripts/test-riscv64.sh {{ part }} {{ args }}

# On Linux, asks for sudo; Go still runs as you. KILD_TEST_ROOT_* in scripts/test-root.sh sets paths, sizes and time limits.
# Run the Go tests that need root (containerd, nftables, btrfs, ZFS, quotas, limits of builds, memory): `just test-root` or `just test-root btrfs zfs`
[group('test')]
test-root *groups:
    @[ "$(uname -s)" = Linux ] || exec sh scripts/test-root.sh # says why not, and stops here
    mapfile -d '' -t keep < <(env -0 | grep -zE '^(HOME|GO[A-Z]+|CGO_ENABLED|KILD_TEST_ROOT_[A-Z_]+)=') && $(command -v sudo) env "PATH=$(go env GOROOT)/bin:$PATH" "${keep[@]}" sh scripts/test-root.sh {{ groups }}

# On Linux with KVM, asks for sudo. The first run builds the guest's kernel into bin/microvm (some ten minutes); needs Rust.
# A test that fails prints its VMs' consoles with Firecracker's log. "host" needs no KVM: what c/microvm does to the machine.
# Test c/microvm with real Firecracker VMs: `just test-kvm`, or parts: `just test-kvm host start suite failures state snapshots builds`
[group('test')]
test-kvm *parts="host start suite failures state snapshots builds":
    '{{ just_executable() }}' test-root $(printf 'microvm-%s ' {{ parts }})

# On Linux with KVM, asks for sudo, takes about 15 minutes and 10 GB. An Incus that is missing is installed with the command Kild
# shows, and stays; the test's machines are in a project of their own (kild-test), which goes at the end. The container needs containerd.
# Test c/kvm with real virtual machines on a real Incus: from start to delete, and by name with a container
[group('test')]
test-incus:
    @[ "$(uname -s)" = Linux ] || { echo "test-incus starts virtual machines on Incus, which needs Linux with KVM. Run it there, or push to a branch check/incus-<name> and read the workflow incus." >&2; exit 2; }
    @[ -c /dev/kvm ] || { echo "test-incus needs /dev/kvm, and this machine has none: turn virtualization on in its firmware, or, in a virtual machine, nested virtualization at its host." >&2; exit 2; }
    mkdir -p {{ bin_dir }}/incus
    go build -buildvcs=false -o {{ bin_dir }}/incus/ ./plugins/container/kvm/cmd/c-kvm ./plugins/container/container/cmd/c-container ./plugins/network/bridge/cmd/net-bridge
    go test -c -buildvcs=false -tags incus -o {{ bin_dir }}/incus/kvm.test ./plugins/container/kvm
    @# The screen of a machine is looked at with Chrome; without it that part is skipped.
    if command -v google-chrome >/dev/null; then sh scripts/test-display.sh {{ bin_dir }}/incus/display; fi
    sudo env "KILD_TEST_INCUS=$(realpath {{ bin_dir }}/incus)" "KILD_TEST_DISPLAY=$(realpath -q {{ bin_dir }}/incus/display || true)" "KILD_TEST_CONTAINERD=${KILD_TEST_CONTAINERD:-}" {{ bin_dir }}/incus/kvm.test -test.v -test.run "^TestRealIncus$/${KILD_TEST_INCUS_ONLY:-}" -test.timeout "${KILD_TEST_INCUS_TIMEOUT:-40m}"

# Run a real server and a node as two systemd containers: join, sandbox, crash, cut link, drain, remove (Linux with Docker; --mesh, --keep, --clean)
[group('test')]
two-nodes *args:
    sh scripts/two-nodes.sh {{ args }}

# 200 runs of a workflow go on while Kild and the app are killed again and again and a new version comes (Linux with Docker; --keep)
[group('test')]
test-workflows *args:
    sh scripts/two-nodes.sh {{ args }} "--run=bun test/workflows/crash.ts"

# The archive and the restore on real servers: twenty kills, a stop, a crash, a blocked destination. About 10 minutes each.
# Prove point-in-time recovery against Postgres images (Linux with Docker): `just test-pitr` or `just test-pitr postgres:17`
[group('test')]
test-pitr *images="postgres:13 postgres:19":
    KILD_TEST_PITR_IMAGES="{{ images }}" go test ./core/pitr -run '^TestLivePostgres$' -count=1 -v -timeout 60m

# Somebody writes the same number into Postgres, two volumes and a key-value store. The environment goes back to a point and to
# a moment, and is undone; every number is compared with what was promised. On Linux, asks for sudo. About 10 minutes.
# Prove going back in time on btrfs and ZFS
[group('test')]
test-timetravel:
    '{{ just_executable() }}' test-root timetravel

# How long a sleeping service takes to wake (D373), and that a missing image is pulled and told; and that a command whose
# input breaks off never takes it for a whole one, and that a swap limit holds. A minute. The same for containerd is part of `just test-root container`.
# Prove waking on a real Docker daemon (25 or newer)
[group('test')]
test-wake-docker:
    KILD_DOCKER_CONFORMANCE=1 KILD_DOCKER_RUN='container/(exec-input|swap-limit)' go test ./plugins/container/docker -run '^(TestWakeLive|TestStopPausedByHandLive|TestListPortsLive|TestConformance)$' -count=1 -v -timeout 10m

# The model is made up; fx's releases are downloaded and checked. About a minute.
# Test coding tasks with the real fx (Linux): `just test-fx` or `just test-fx 0.0.21`
[group('test')]
test-fx *versions:
    sh scripts/test-fx.sh {{ versions }}

# The attack list, cancelling, limits, types and roles of SQL over HTTP, each image in a container of its own.
# Test functions' SQL against real databases (Docker): `just test-sql` or `just test-sql postgres:17`
[group('test')]
test-sql *images:
    sh scripts/test-sql.sh {{ images }}

# Rehearse, upgrade with a crash in the middle, compare and go back, for each pair of images. About 3 minutes a pair.
# Prove guided Postgres upgrades on real images (Linux with Docker): `just test-pgupgrade` or `just test-pgupgrade postgres:16=postgres:19`
[group('test')]
test-pgupgrade *pairs="postgres:13=postgres:19 postgres:17-alpine=postgres:18":
    KILD_TEST_PGUPGRADE="{{ pairs }}" go test ./core/pgupgrade -run '^TestLiveUpgrade$' -count=1 -v -timeout 28m

# What the members of a high-availability group run (docs/33, pgha): Postgres by digest from images/postgres-ha/bases, Patroni by checksum.
# Build it as kild-postgres-ha:<major>, or as another name: `just build-postgres-ha 18 registry.example.com/postgres-ha`
[group('build')]
build-postgres-ha major="18" name="kild-postgres-ha":
    @grep -q '^{{ major }} ' images/postgres-ha/bases || { echo "images/postgres-ha/bases has no Postgres {{ major }}. It has: $(sed -n 's/^\([0-9]*\) .*/\1/p' images/postgres-ha/bases | xargs)" >&2; exit 1; }
    docker build --build-arg BASE="$(sed -n 's/^{{ major }} //p' images/postgres-ha/bases)" -t "{{ name }}:{{ major }}" images/postgres-ha

# Raise the version for every change of images/postgres-ha: groups on the old images keep them. One major after another, because Hugging Face limits uploads.
# Needs Docker signed in to cr.hf.co: docker login cr.hf.co -u <name>, with a token that may write.
# Build and publish the group's images for amd64 and arm64: `just publish-postgres-ha 1.0.1`
[group('build')]
publish-postgres-ha version name="cr.hf.co/lu2000luk/kild-postgres-ha":
    set -e; for v in $(sed -n 's/^\([0-9][0-9]*\) .*/\1/p' images/postgres-ha/bases); do \
        if docker buildx imagetools inspect "{{ name }}:$v-{{ version }}" >/dev/null 2>&1; then echo "$v-{{ version }} is there already"; continue; fi; \
        docker buildx build --platform linux/amd64,linux/arm64 --build-arg BASE="$(sed -n "s/^$v //p" images/postgres-ha/bases)" \
            -t "{{ name }}:$v-{{ version }}" -t "{{ name }}:$v" --push images/postgres-ha; \
    done

# About 1 GB of downloads and eight minutes a version. The cluster is a kind one, deleted at the end.
# Prove c/kubernetes and v/csi on a real cluster, with both conformance suites (Linux with Docker, kind, kubectl): `just test-kubernetes` or `just test-kubernetes kindest/node:v1.34.11`
[group('test')]
test-kubernetes *images:
    bash scripts/test-kubernetes.sh {{ images }}

# c/kubernetes is a Go module of its own, which `go test ./...` does not enter: client-go must never reach kild.
# Test and vet c/kubernetes and v/csi without a cluster
[group('test')]
test-kubernetes-unit *args:
    cd plugins/container/kubernetes && go test -vet=all ./... {{ args }}

# Build the packages c-kubernetes-<version>.kpkg and v-csi-<version>.kpkg into a folder (MINISIGN_KEY signs them); publishes nothing
[group('build')]
pack-kubernetes out="plugins/container/kubernetes/dist":
    sh scripts/pack-kubernetes.sh {{ out }}

# Parts: sync, async (ten kills of the primary each; KILD_TEST_PGHA_KILLS), voters, moves, two, archive. 3 to 12 minutes each; one at a time on a machine.
# Prove high-availability groups with real Patroni, etcd and HAProxy (Linux with Docker): `just test-pgha` or `just test-pgha sync:19`
[group('test')]
test-pgha *parts="sync:18 async:18 voters:18 moves:18 two:18 archive:18":
    for v in $(printf '%s\n' {{ parts }} | sed 's/.*://' | sort -u); do '{{ just_executable() }}' build-postgres-ha "$v"; done
    KILD_TEST_PGHA="{{ parts }}" go test ./core/pgha -run '^TestLiveGroup$' -count=1 -v -timeout 100m

# Nine images and about forty builds: 20 to 40 minutes the first time, some 8 GB of disk.
# Build and call a function in every language of f/source (Linux with Docker): `just test-presets` or `just test-presets rust`
[group('test')]
test-presets preset="":
    KILD_TEST_PRESETS=docker go test ./plugins/function/source -run '{{ if preset == "" { "." } else { "/^" + preset + "$" } }}' -count=1 -v -timeout 55m

# About 1 GB of downloads. The calls need tools/f-wasm built (cargo build), or KILD_F_WASM naming a program.
# Compile a WebAssembly function in every language and call it (Linux with Docker): `just test-wasm-presets` or `just test-wasm-presets rust`
[group('test')]
test-wasm-presets language="":
    #!/usr/bin/env sh
    set -eu
    KILD_TEST_WASM_OUT="$(mktemp -d)"
    trap 'rm -rf "$KILD_TEST_WASM_OUT"' EXIT
    export KILD_TEST_WASM_OUT KILD_TEST_WASM_PRESETS=docker
    go test ./plugins/function/wasm/presets -run '^TestPresets$/{{ if language == "" { "." } else { "^" + language + "$" } }}' -count=1 -v -timeout 40m
    go test ./plugins/function/wasm -run '^TestLanguagesAnswer$' -count=1 -v -timeout 10m

# KILD_F_WASM names a built f-wasm, else it is built. KILD_COMPONENT_WASM_SANDBOX=best-effort where there is no Landlock.
# Build the Rust SDK's hello component as WebAssembly and put it through the egress conformance suite under the real f-wasm (needs cargo with wasm32-wasip2)
[group('test')]
test-wasm-component:
    #!/usr/bin/env sh
    set -eu
    exe=
    [ "$(go env GOOS)" != windows ] || exe=.exe
    if [ -z "${KILD_F_WASM:-}" ]; then
        (cd tools/f-wasm && cargo build --release --locked)
        KILD_F_WASM="$PWD/tools/f-wasm/target/release/f-wasm$exe"
    fi
    export KILD_F_WASM
    (cd sdk/rust && cargo build --release --locked -p hello-egress --target wasm32-wasip2)
    go test ./core/component/wasmhost -run '^TestWasmComponentRealRunner$' -count=1 -v
    dir="$(mktemp -d)"
    trap 'rm -rf "$dir"' EXIT
    go build -o "$dir/kild$exe" ./cmd/kild
    cp "$KILD_F_WASM" "$dir/f-wasm$exe"
    "$dir/kild$exe" conformance --kind egress --wasm sdk/rust/target/wasm32-wasip2/release/hello-egress.wasm

# Run kild-tcp's tests (tools/kild-tcp; Rust, from its rust-toolchain.toml)
[group('test')]
test-kild-tcp:
    cd tools/kild-tcp && cargo test --locked

# Without an argument, a language whose tools are missing is skipped; a named one must be there.
# Drive a component of every SDK through sdk/BEHAVIOUR.md: `just test-sdks` or `just test-sdks rust,python` (needs cargo, uv; bun install in sdk/ts)
[group('test')]
test-sdks langs="":
    sh scripts/test-sdks.sh {{ langs }}

# Run the tests of the Terraform provider (sdk/terraform, a module of its own) against Kild's API in memory; needs no Terraform
[group('test')]
test-terraform-provider *run="1":
    cd sdk/terraform && go vet ./...
    KILD_TEST_TERRAFORM='{{ run }}' go test ./core/api -run '^TestTerraform' -count=1

# On Linux (amd64). Downloads the three by checksum into a temporary folder; no account, no registry, nothing installed.
# Real OpenTofu, Terraform and Pulumi with the provider against `kild dev`: `just test-terraform` or `just test-terraform tofu`
[group('test')]
test-terraform *programs:
    bash scripts/test-terraform.sh {{ programs }}

# Pack the Rust and Python hello components into a folder, then install every package on a real host (needs cargo with both musl targets, uv)
[group('test')]
sdk-packages dir="dist":
    mkdir -p "{{ dir }}"
    go build -o "{{ dir }}/kild-pack" ./cmd/kild
    KILD="$(cd "{{ dir }}" && pwd)/kild-pack" sh -c 'sh sdk/rust/template/pack.sh && KILD_COMPONENT_SOURCE="$PWD/sdk/python" sh sdk/python/template/pack.sh && KILD_COMPONENT_SOURCE="$PWD/sdk/python" sh sdk/python/examples/pack.sh'
    cp sdk/rust/template/*.kpkg sdk/python/examples/*.kpkg "{{ dir }}/"
    for f in sdk/python/template/*.kpkg; do cp "$f" "{{ dir }}/python-$(basename "$f")"; done
    KILD_SDK_PACKAGES="$(cd "{{ dir }}" && pwd)" go test ./test/sdkcheck/ -run '^TestSdkPackages$' -count=1 -v

# Run web unit tests (web/ `test` script)
[group('test')]
test-web: _web-deps (_web "run" "--if-present" "test")

# Let Bombadil look for faults in this checkout's web app once, with demo data (all settings: bun web/bombadil/run.ts)
[group('test')]
[positional-arguments]
bombadil *args:
    bun web/bombadil/run.ts once "$@"

# The same in the background until stopped, on master or --dir <checkout>; builds again when that changed
[group('test')]
[positional-arguments]
bombadil-watch *args:
    bun web/bombadil/run.ts watch "$@"

# Whether Bombadil runs, and what it found
[group('test')]
bombadil-status:
    bun web/bombadil/run.ts status

# Stop Bombadil in the background; --all also removes what it found and its browser
[group('test')]
[positional-arguments]
bombadil-stop *args:
    bun web/bombadil/run.ts stop "$@"

# Everything CI checks, in CI's order: lint, test, build, drift
[group('test')]
check: lint test build check-drift
    @echo "✓ all checks passed"

# ─── lint and format ──────────────────────────────────────────────────────────

# Lint Go, protobuf and web
[group('lint')]
lint: lint-go lint-proto lint-web

# go vet, then golangci-lint (standard linter set)
[group('lint')]
lint-go:
    go vet ./...
    golangci-lint run ./...
    sh scripts/check-usercli.sh # the slim CLI build links no server code (D175)

# `just lint-kild-tcp --features window` also lints the window, which compiles FLTK (CMake, a C++
# compiler; on Linux the X11, pango and cairo headers)
# Lint kild-tcp: format, clippy, and that the command links no window library
[group('lint')]
lint-kild-tcp *flags:
    cd tools/kild-tcp && cargo fmt --check
    cd tools/kild-tcp && cargo clippy --all-targets --locked {{ flags }} -- -D warnings
    cd tools/kild-tcp && tree=$(cargo tree --locked -e normal) && if echo "$tree" | grep -i fltk; then echo "the command kild-tcp must not link FLTK: keep it behind the feature window (docs/31)" >&2; exit 1; fi

# Lint the Rust and Python component SDKs: format, clippy, ruff, types
[group('lint')]
lint-sdks:
    cd sdk/rust && cargo fmt --all --check
    cd sdk/rust && cargo clippy --locked --workspace --all-targets --all-features -- -D warnings
    cd sdk/python && uv sync --locked && uv run ruff check && uv run ruff format --check && uv run mypy

# buf lint and buf format check
[group('lint')]
lint-proto:
    buf lint
    buf format --diff --exit-code

# Check contracts for breaking changes against a git ref (default: base_ref)
[group('lint')]
breaking ref=base_ref:
    sh scripts/buf-breaking.sh "{{ ref }}"

# Web lint and typecheck (web/ `lint` and `typecheck` scripts)
[group('lint')]
lint-web: _web-deps (_web "run" "--if-present" "lint") (_web "run" "--if-present" "typecheck")

# Format Go, protobuf and web sources in place
[group('lint')]
fmt: _web-deps && (_web "run" "--if-present" "fmt")
    go fmt ./...
    buf format -w

# ─── web helpers ──────────────────────────────────────────────────────────────

# Install web dependencies (pass --frozen-lockfile in CI)
[group('setup')]
web-install *flags: (_web "install" flags)

# Install web dependencies once, if web/ exists and they are missing
[private]
_web-deps:
    @if [ -f "{{ web_dir }}/package.json" ] && [ ! -d "{{ web_dir }}/node_modules" ]; then echo "▸ installing web dependencies"; cd "{{ web_dir }}" && bun install; fi

# Run bun in web/, or say it was skipped while web/ does not exist yet
[private]
_web +args:
    @if [ -f "{{ web_dir }}/package.json" ]; then cd "{{ web_dir }}" && bun {{ args }}; \
    else echo "· skipped 'bun {{ args }}': {{ web_dir }}/package.json does not exist yet"; fi

# After a change of a resource's settings or of the provider: its copy of the settings schemas and its reference pages
[group('codegen')]
terraform-docs:
    KILD_UPDATE_TERRAFORM=1 go test ./core/api -run '^TestTerraformKinds$' -count=1
    cd sdk/terraform && KILD_UPDATE_TERRAFORM=1 go test ./internal/provider -run '^TestDocs$' -count=1

# ─── docs site ────────────────────────────────────────────────────────────────

# Regenerate the docs site's reference pages (CLI, settings, API, components) from the code
[group('docs site')]
site-gen: _site-deps
    cd site && bun run gen

# Run the docs site's dev server on :20170
[group('docs site')]
site-dev: _site-deps
    cd site && bun run dev

# Regenerate the reference pages, then build the docs site to site/dist (fails on broken links)
[group('docs site')]
site-build: site-gen
    cd site && bun run build

# Install the docs site's dependencies once, if they are missing
[private]
_site-deps:
    @if [ ! -d site/node_modules ]; then echo "▸ installing docs site dependencies"; cd site && bun install; fi

# ─── parity ───────────────────────────────────────────────────────────────────

# Run the Railway parity checklist (test/parity/checklist.json) against a fresh `kild dev --reset` (ports KILD_PARITY_PORTS, default 20100-20149)
[group('parity')]
parity *args:
    KILD_PARITY=1 go test -count=1 ./test/parity/... {{ args }}

# Show the parity checklist: counts, and every pending item with the area that owns it
[group('parity')]
parity-status:
    go test -count=1 -run TestChecklistDrift -v ./test/parity/
