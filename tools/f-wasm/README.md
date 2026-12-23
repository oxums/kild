# f-wasm

Runs Kild's WebAssembly functions (`f/wasm`, [docs/10](../../docs/10-functions-sandboxes-ai.md#wasm-functions-fwasm-p4-d123)): one process per server, Wasmtime 48 (LTS), WASI 0.2, and 0.3 when switched on. The Go component `plugins/function/wasm` starts it, feeds it and restarts it. Nobody runs it by hand.

```sh
cargo test                       # on Linux also the sandbox (tests/sandbox.rs)
cargo build --release            # target/release/f-wasm
sh guests/build.sh               # rebuild tests/guests/*.wasm (checked in)
target/release/f-wasm compile [--fuel] [--wasi03] app.wasm app.cwasm   # a precompiled component, for functions.wasm.allow_precompiled
KILD_F_WASM=$PWD/target/release/f-wasm go test ../../plugins/function/wasm/   # from this directory
cargo zigbuild --release --target x86_64-unknown-linux-musl   # the released form, from any system
```

`rust-toolchain.toml` pins the Rust that builds the program and the checked-in guests: Rust 1.99.1 with its `wasm32-wasip2` target, wasip2 2.0.2, wasip3 0.12.0 and wit-bindgen 0.57.1 (for `wit/kild-function` and `wit/kild-component`), without std (`guests/src/small.rs`). `guests/build.sh` also copies the starter to `core/functions/starter/wasm/`, which the server embeds.

CI is [f-wasm.yml](../../.github/workflows/f-wasm.yml): both architectures, the sandbox with glibc and with musl, Windows, the Go component against the real program, RustSec. A tag `f-wasm-v<version>` publishes the static Linux programs.

## Control: stdin and stdout, one JSON object per line

1. The first line on stdin is the settings (`Config` in `src/config.rs`; unknown and missing fields are errors, so the two sides cannot drift apart silently).
2. The runner answers `{"event":"ready","network":"unix","address":"/…/fn.sock","version":"0.1.0 (Wasmtime 48.0.12)","warnings":[]}` once it serves, or `{"event":"fatal","error":"…"}` and exits with 1.
3. Then commands on stdin, each with an `id`, and events on stdout:

| Command | Answer |
|---|---|
| `{"id":1,"op":"deploy","function":{…}}` (`FunctionSpec`) | `{"event":"reply","id":1,"exports":["http","schedule"]}` when the function serves (what the component answers), or `{"event":"reply","id":1,"error":"…"}`: the version before it keeps serving |
| `{"id":2,"op":"remove","function":"res_1"}` | `reply` |
| `{"id":3,"op":"node","node":{"deny":[],"allow":[],"host":[],"hostPorts":[]}}` | `reply`. The server's network rules, replaced as a whole |
| `{"id":4,"op":"api","address":"127.0.0.1:40123","key":"…","functions":{"res_1":{"token":"kdt_…","ends":1766000000000,"origin":"https://kild.example.com"}}}` | `reply`. The way to Kild's data API, replaced for the functions it names and left for the others. `"token":""`: none |
| `{"id":5,"op":"drain"}` | none: stops listening, waits for running calls and their answers (up to `drainMs`), exits with 0 |

Deploys run side by side and may be answered out of order. Deploying again with the same digest does not compile again, so a new variable or egress policy takes effect at once. For one function the order of the commands counts: a deploy that a later deploy or `remove` of the same function overtook is answered with an error and changes nothing.

Other events: `{"event":"log","function":"res_1","level":"info","text":"…","time":1766000000000,"invocation":"inv_1","trace":"…","span":"…"}` (stdout is `info`, stderr `error`, Kild's own notes `warn`; `trace` and `span` only when the call had a traceparent) and `{"event":"dropped","function":"res_1","lines":12}` (lines of this function that were lost, because its project printed more than its share of the queue or the reader was too slow). An error longer than 4 KiB is cut.

The end of stdin ends the process at once.

## Calls: HTTP/2 without TLS

On the socket named in `ready`. The request format, the signature and the result trailer are documented on `StreamEndpoint` in [function.proto](../../proto/kild/function/v1/function.proto). What the runner answers in a function's place:

| `x-kild-fn-error` | Status | When |
|---|---|---|
| `unauthorized` | 401 | Not signed, too old, or an invocation id that already ran |
| `not_found` | 404 | No such function: deploy it again |
| `busy` | 429 | The function's own concurrency is used up |
| `busy` | 503 | No free slot in the pool, or in the project's share of it (`projectShare`), for `poolWaitMs` |
| `timeout` | 504 | It ran out of time before it answered |
| `failed` | 502 | It crashed, ran out of memory or fuel, answered nonsense, or its `scheduled()` or `queue()` returned an error |

`x-kild-fn-result` (base64 of an `InvokeResponse`) comes with every answer: as a trailer after a body, as a header when there is no body to follow (HEAD, 204, 304) and on the answers above. An error in the trailer means the function failed after it had started to answer.

Both `busy` answers have `Retry-After`; the function did not run, so the call may be sent again with the same invocation id.

A call stops when its client goes away.

**Typed calls** (`src/world.rs`). When the component exports `kild:function/schedule` or `/queue` ([WIT](../../wit/kild-function/kild-function.wit)) and the signed trigger is `schedule` or `queue`, the runner reads the POST and calls the export: success is 204, or 200 with `{"retry":[…]}`. The caller sees no difference to a component that answers HTTP.

**Warm instances** (`src/reuse.rs`). With `reuse` in its `FunctionSpec` a function's instance goes back into a list after a call that ended well, left nothing open and used less than `reuseMemoryPercent` of its memory. The list is keyed by the deployed version. An idle instance holds its slots and memory, so it is dropped as soon as a call would have to wait for them.

**Kild's data API** (`src/data_api.rs`). A function with a token finds it in `KILD_TOKEN`, with `KILD_API` next to it, as they were when its instance started. In `wasi:config` they are `kild.token` and `kild.api`, read anew each time: a token that is replaced while a call runs is what the next read answers. A variable of the function's own that has one of the first two names stays what it is. A warm instance is not used again when the token in its environment ends within the function's timeout, or when the function got or lost its token since.

- Who asks: the runner puts `x-kild-function` (the function's id) and `x-kild-door` (the `key` of `op: api`, which proves that the runner wrote the first) on what it passes on, in place of what the function sent under these names. Kild takes a token only from its own function.
- Where tokens and the key are: in the memory of this process and of the Go component. Never in a file, a log line or an error. A line over `log_line_bytes` is cut before a token and never inside one, because Kild hides tokens line by line. The process gets them after each start, before its functions.
- What passes the egress rules: requests to the host `kild.internal` (any scheme and port), and to the function's `origin` (the same scheme, host and port) with a path under `/v1/data/`. Both go to `address` over plain HTTP, whatever the policy, the function's own list and the egress device say. Only the data API listens there, and it judges the path as the function wrote it.
- What does not: everything else at the origin (the rest of Kild's API), the same listener by its address or as `localhost`, and all of it for a function without a token. `kild.internal` is never looked up.
- The runner never adds a token to a request of the function. A function that is talked into fetching an address must not hand over its rights along with the answer.

**Spin's interfaces** (`src/spin.rs`, `wit/spin`). `fermyon:spin` 2.0.0 `variables`, `key-value` and `postgres`, and the draft of `wasi:config` that Spin has. Names are looked up in the function's variables (`SPIN_VARIABLE_<NAME>`, `SPIN_KV_<LABEL>`), stores and databases are requests to the data API that the runner writes itself, with the function's token and always to `kild.internal`. [docs/10](../../docs/10-functions-sandboxes-ai.md#importing-spin-apps-d367) has the table.

**Compiled code from the server** (`src/cache.rs`, [docs/10](../../docs/10-functions-sandboxes-ai.md#a-shared-compile-cache-d367)). `ready` has `"targets":["…","…"]`: what code must be compiled for to load here, without and with fuel. A `FunctionSpec` may have `"compiled":{"path":"…","target":"…","key":"<hex>","signature":"<hex>"}`: the runner reads the file once, checks the Ed25519 signature over what it read, and loads it. If anything does not fit it compiles the component and says why in the reply (`"unused":"…"`). `f-wasm precompile` is the other half: one JSON line (`target`, `maxBytes`, `memoryBytes`, `threads`, `sandbox`) and the component on stdin, the compiled code on stdout. It enters the sandbox before it reads the component, and exits with 1 and the reason on stderr.

**Fuel**. A function with `fuel` is compiled for a second engine, which starts with the first such function. The compile cache tells the two apart.

Guests share the threads. One that computes for longer than a tick (`epochTickMs`) takes turns with the others like it, on all threads but one, so loops never keep short calls or connections waiting (`Fair` in `src/call.rs`). What the runner holds in its own memory for a call (handles, headers, pieces of bodies) counts against `projectShare` and `maxMemoryTotal` too, by what each handle really holds, looked at after every call the guest makes to the host (`src/held.rs`). A request under way counts 512 KiB until its connection is gone, and a call that came with a body 128 KiB for what waits of it. An answer of the data API that the runner reads itself (Spin's interfaces) counts three times its size until the guest has it, and a table 8 bytes for each element. One set of headers, written by a guest or answered by a server, has at most 64 KiB, and one call to the host carries at most 128 KiB.

One project's functions together take at most `projectShare` percent of the slots, of `maxMemoryTotal`, of the threads that look names up and of the log lines that wait (`Project` in `src/limits.rs`). Components are compiled on `compileJobs` threads.

## Sandbox (Linux)

In this order, before the first component is read: certificates loaded, socket bound, then no capabilities, no new privileges, no core dumps, Landlock (the state directory, the files name resolution reads, no new ports), seccomp (TCP and UDP only, no listening, no processes, no signals to others; anything unknown is answered "not implemented"). `sandbox: strict` refuses to start when one of these is missing. It does accept an older Landlock: the rule against new ports needs Linux 6.7 and the one for signals and abstract sockets 6.12, and seccomp refuses listening, unix sockets and signals to others on every kernel.

What it cannot stop, should a guest ever run native code in this process: reading the other functions' variables, calls and tokens, the signing key, and connecting to any address over TCP and UDP (the egress rules are checked in this process). It could also leave a changed compile in `cache/` for the next start: after an update for a Wasmtime escape, delete that directory.

## Components

`f-wasm component` runs one Kild component written as WebAssembly ([docs/04](../../docs/04-component-system.md#webassembly-built-d367)) in a process of its own. `core/component/wasmhost` starts it, one for each instance, and `src/component.rs` describes the protocol at its top:

1. Everything on stdin and stdout is a frame: a length (4 bytes, big endian) and so many bytes. The first on stdin is the settings, one JSON object (`Settings`; unknown and missing fields are errors).
2. When the component asks for its first call, the answer with id 0 and code 0 says "ready".
3. A call is an id (8), the length of the method (2), the method (`/kild.egress.v1.EgressService/Ensure`) and the request. An answer is the id, a code (4, Connect's numbers, 0: fine) and the response or the error's text.
4. An answer with id 0 and another code says why the process ends, and it exits with 1. 4: over a time limit. 8: over the memory or another limit. 9: this component, its manifest or this server does not allow it, so starting again changes nothing. 13: it crashed.
5. stderr has its log, one JSON object per line. The end of stdin ends the process.

The guest side is [`wit/kild-component`](../../wit/kild-component/kild-component.wit): a `wasi:cli/run` program that calls `next` and `reply` in a loop. `sdk/rust/wit` is a copy, and a test compares the two.

**Sandbox.** The same walls as above, entered before the component is read into the compiler, but without any file (the file itself is read before; with `internet` the ones name resolution reads) and without a state directory. Without `internet` there are no sockets either. What it cannot stop, should a component run native code: reading its own configuration, and with `internet` connecting to any address over TCP and UDP.

```sh
cargo test --test component       # guests/src/component.rs is the component it runs, checked in as tests/guests/component*.wasm
just test-wasm-component          # the Rust SDK's template through the whole conformance suite
```

## Updating Wasmtime

Pinned to one patch release in `Cargo.toml` (all four `wasmtime*` crates together) and in `VERSION` in `src/lib.rs`. Read the release notes and the advisories, update, run the tests, release. A new LTS comes every 12th release and is supported for 24 months.
