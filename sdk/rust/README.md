# kild-component

Write [Kild](https://github.com/lu2000luk/kild) components in Rust. A component is a program the Kild host starts. This crate does what all of them share: the handshake and the token, serving Connect over HTTP/2, the configuration's checks, health, logs, and a clean stop. You write what the component is, how it takes its configuration, and the service of its kind.

## Quick start

`kild components new --lang rust` writes a project that builds and passes its checks. The same project is in [`template/`](https://github.com/lu2000luk/kild/tree/master/sdk/rust/template). By hand:

```toml
[dependencies]
kild-component = { git = "https://github.com/lu2000luk/kild", features = ["egress"] } # not on crates.io yet
serde = { version = "1", features = ["derive"] }
serde_json = "1"
```

```rust,no_run
use std::sync::{Arc, Mutex};

use kild_component::egress::v1::*;
use kild_component::{Component, ConnectError, Env, Info, RequestContext, Response, Result, Router, ServiceRequest, ServiceResult};
use serde_json::json;

#[derive(Default, serde::Deserialize)]
#[serde(default)]
struct Config {
    address: String,
}

struct Hello {
    env: Env,
    config: Mutex<Config>,
}

impl Component for Hello {
    type Config = Config;

    fn info(&self) -> Info {
        Info {
            id: "e/hello",
            kind: "egress",
            version: env!("CARGO_PKG_VERSION"),
            display_name: "Hello",
            contracts: &[("egress", &["1.0"])],
            live_reload: true,
            instance_schema: json!({"type": "object", "properties": {"address": {"type": "string", "title": "Address", "default": ""}}}),
            ..Info::default()
        }
    }

    async fn configure(&self, config: Config) -> Result<()> {
        self.env.log.info("configured", json!({"address": config.address}));
        *self.config.lock().unwrap() = config;
        Ok(())
    }

    fn services(self: Arc<Self>, router: Router) -> Router {
        router.add_service(self)
    }
}

impl EgressService for Hello {
    async fn ensure(&self, _: RequestContext, request: ServiceRequest<'_, EnsureRequest>) -> ServiceResult<EnsureResponse> {
        if request.project_id.is_empty() {
            return Err(ConnectError::invalid_argument("project_id is required"));
        }
        Response::ok(EnsureResponse { public_address: self.config.lock().unwrap().address.clone(), ..Default::default() })
    }
    // The methods left out answer `unimplemented`.
}

fn main() {
    kild_component::main(|env| Ok(Hello { env, config: Mutex::default() }))
}
```

## The parts

| | |
|---|---|
| Features | One per kind: `ai`, `buildcache`, `builder`, `chat`, `container`, `dns`, `egress`, `files`, `function`, `ingress`, `kv`, `network`, `queue`, `source`, `storage`, `telemetry`, `volume`. `kild_component::<kind>::v1` then has its service trait and messages. No protoc and no buf needed |
| `main(new)` | Runs the component and never returns. `new` gets an `Env` |
| `Env` | `instance_id`, `state_dir` (the instance's own folder), `log` |
| `env.log` | `debug`, `info`, `warn`, `error`, each with a message and `json!({..})` or `None`. `println!` works too, but fails once the host has died, so use `env.log` in `close` |
| `Component` | Needed: `Config`, `info`, `configure`, `services`. With a default: `validate`, `validate_binding`, `test`, `resolve_options`, `migrate`, `reconcile`, `health`, `close`, `grace` |
| `Result`, `?` | Any error type. Its text reaches the admin, so say what happened, why, and how to fix it |
| `ConnectError` | An error with a code (`ConnectError::not_found("..")`), for the methods of a service |

Good to know:

- **Requests are borrowed.** `request.project_id` is a `&str` into the message. `request.to_owned_message()` gives one to keep.
- **Messages** need `..Default::default()`. A message inside a message is set with `.into()`, and so is an enum value.
- **Streams.** A method that answers with a stream returns `Response::stream_ok(stream)` with any `futures::Stream`; one that receives a stream gets an `InboundStream`. [`examples/check.rs`](https://github.com/lu2000luk/kild/blob/master/sdk/rust/examples/check.rs) has all four shapes.
- **Several services** on one type: give each its own small struct with an `Arc` of the component, as in `examples/check.rs`.
- **Blocking code** in a handler holds up nobody else. `tokio::task::spawn_blocking` is still better for it: only then can a call be cancelled while it waits. A task you start with `tokio::spawn` has no such protection.
- **A panic** in a handler is an error of that call, and a line in the log. Keep `panic = "unwind"`, which is the default.
- **A stop** lets the running calls finish for `grace` (3 seconds), then runs `close`, which has one second. The process ends then, whatever still runs.

## Test it

```sh
cargo build && kild conformance --kind egress target/debug/hello-egress
```

## Pack it

[`pack.sh`](https://github.com/lu2000luk/kild/blob/master/sdk/rust/template/pack.sh) of the template builds static programs for Linux on amd64 and arm64 from Linux, macOS or Windows, without a C compiler, and writes the `.kpkg`. The crate itself has no C code; one you add with C code needs a C compiler for that system.

## As WebAssembly

A `chat`, `dns` or `egress` component can be one `.wasm` file for every system, which Kild runs in a sandbox: it reaches only the hosts its manifest names, and nothing else on the server. The source stays the same.

```sh
rustup target add wasm32-wasip2   # once
cargo build --release --target wasm32-wasip2
kild conformance --kind egress --wasm target/wasm32-wasip2/release/hello-egress.wasm   # needs f-wasm
sh pack.sh wasm                   # writes hello-egress-0.1.0-wasm.kpkg
```

Different there ([all of it](https://github.com/lu2000luk/kild/blob/master/sdk/BEHAVIOUR.md#webassembly)):

- **One call at a time**, at most `component.wasm.call_timeout` (30 seconds) long.
- **A panic ends the component**, and Kild starts it again with an empty memory. Return errors.
- **`env.state_dir` is empty**: there are no files. The template keeps its paths in memory then.
- **No tokio runtime**, so no timers, sockets or `tokio::spawn`. For HTTP use a client that blocks over `wasi:http` ([waki](https://crates.io/crates/waki), for example), and declare `internet` with the hosts in `manifest.yaml`.
- `#[cfg(target_family = "wasm")]` holds what only this build needs.

## What differs from the Go SDK

- The configuration arrives as your own type. Whole numbers written as `2.0` fit integers.
- A binding's configuration has its own check, `validate_binding`.
- There is no `CheckOnConfigure`: call your check from `configure`.
- On Windows it listens on loopback TCP, because Rust has no unix sockets there.
- `pattern`, `format`, `multipleOf`, `uniqueItems` and `oneOf` of the schema are checked by the host only.

## Work on it

In Kild's repository: `just test-sdks rust` and `just lint-sdks`. [`sdk/BEHAVIOUR.md`](https://github.com/lu2000luk/kild/blob/master/sdk/BEHAVIOUR.md) says what every SDK must do. `kild.binpb` holds the contracts, and `just gen` writes it.
