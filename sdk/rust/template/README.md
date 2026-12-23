# hello-egress

A Kild component in Rust. It is an egress component: it gives every project a path out of the platform.

- `src/main.rs`: the component.
- `manifest.yaml`: what Kild reads before it starts it.
- `pack.sh`: writes the package.

## Try it

```sh
cargo build
kild conformance --kind egress target/debug/hello-egress
```

That starts the component the way Kild does and runs every check of its kind against it. `cargo test` runs its own tests.

## Install it

```sh
rustup target add x86_64-unknown-linux-musl aarch64-unknown-linux-musl   # once
sh pack.sh                                                               # writes hello-egress-0.1.0.kpkg
kild components packages add hello-egress-0.1.0.kpkg
```

The package holds static programs for Linux on amd64 and arm64, and `pack.sh` can build them on Linux, macOS and Windows (Git Bash). A server takes a package without a signature only when `component.packages.allow_unsigned` is on; `kild components pack --help` says how to sign one.

### As WebAssembly

```sh
rustup target add wasm32-wasip2   # once
sh pack.sh wasm                   # writes hello-egress-0.1.0-wasm.kpkg
```

One file for every system, which Kild runs in a sandbox: it sees no files, and reaches only the hosts you list in `manifest.yaml` under `permissions`. This component keeps its paths in memory then, so they are gone after a restart until Kild asks for them again. More in the [SDK's README](https://github.com/lu2000luk/kild/blob/master/sdk/rust/README.md#as-webassembly).

## Change it

- Another kind (`dns`, `storage`, …): change the feature in `Cargo.toml`, `kind` and `contracts` in `src/main.rs` and in `manifest.yaml`, and implement that kind's service. Methods you leave out answer "unimplemented".
- Settings: `Config` and `instance_schema` in `src/main.rs`. Kild makes the form out of the schema.
- A new version: `version` in `Cargo.toml`.

What an error means: [troubleshooting](https://github.com/lu2000luk/kild/blob/master/site/src/content/docs/guides/write-a-component.mdx#troubleshooting). Everything else is in the [SDK's README](https://github.com/lu2000luk/kild/blob/master/sdk/rust/README.md).
