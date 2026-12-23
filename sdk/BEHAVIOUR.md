# What a component does, in any language

A component is a program the Kild host starts. This list is the contract between the two. It was read out of the host (`core/component`) and the Go SDK, and it is the definition: an SDK is right when it does what is written here, not when it looks like another SDK. `test/sdkcheck` drives a small component written with each SDK through it, as a black box: `just test-sdks`.

## Start

1. **Only the host starts it.** Without `KILD_COMPONENT_MAGIC=6f1d3c2e-kild-component-v1` the program prints a hint on standard error with the exact `kild conformance` command for the way it was started, prints nothing on standard output and exits with 1.
2. **One protocol version.** `KILD_COMPONENT_PROTOCOL` is a comma list of the versions the host speaks. If it is set and `1` is not in it, the program says both sides' versions on standard error and exits with 1. Empty: go on.
3. **A token, or no start.** Without `KILD_COMPONENT_TOKEN` the program says so on standard error and exits with 1. It never serves without one: loopback TCP is open to every user of the machine.
4. **Where it listens.** `KILD_COMPONENT_TRANSPORT` is `auto` (or empty), `unix` or `tcp`. `unix` and `auto` listen on `KILD_COMPONENT_SOCKET` (empty: `kild-c-<pid>.sock` in the temporary directory) after removing a stale socket there. When the socket cannot be made (Windows without support, a path longer than the system allows: 107 bytes on Linux, 103 on macOS), `auto` falls back to `127.0.0.1` with a free port and logs why; `unix` exits with 1 and an error that names the path, the reason and the settings to change (`component.socket.dir`, or `component.transport`).
5. **The start line.** Once it listens, it writes exactly one line on standard output, `kild|1|unix|<path>` or `kild|1|tcp|127.0.0.1:<port>`, and flushes it. The SDK writes nothing else there, before or after. What the author's code prints there does not break the component as long as each line is complete: the host logs it.
6. **HTTP/2 without TLS, with prior knowledge**, carrying the Connect protocol with binary Protobuf: unary, server streaming, client streaming and both ways. The host offers gzip and never needs it.

## Every call

7. **The token first.** Every request needs `Authorization: Bearer <token>`, compared in constant time, before anything else: also health, also a path that does not exist. Otherwise HTTP 401.
8. **A handler that crashes** (a panic, an exception) is an error for that call only. The process, other calls and later calls go on, and the reason is on standard error.
9. **A typed error** (`not_found`, `invalid_argument`, …) reaches the host with its code and its message unchanged.
10. **What it does not implement** (a method left out, an unknown method or service) answers `unimplemented`.
11. **Large messages.** A single message of 4 MiB and more works in both directions. The SDK sets no limit: only the host can call it.
12. **Handlers do not block each other** or the health check, even when one waits in blocking code. TypeScript is the exception: Node has one thread.

## `kild.component.v1`

13. **GetInfo** answers before any configuration. The contracts are `component: ["1.0"]` plus what the author lists. A missing schema is `{"type":"object"}`, a missing config version is 1. The host's own contract list is only information: the component always answers with its own.
14. **ValidateConfig** returns problems as data, never as an error: first the schema's, then, if there are none, the author's `validate`. An empty config is `{}`. Paths are JSON pointers. Path, code and message are the ones `sdk/go/schema` gives (see below).
15. **Configure** runs one at a time. A `config_version` other than 0 and the component's own is `failed_precondition`. Schema or `validate` problems are `invalid_argument`, with the message `<path> <message>` joined with `; `. An error from the author's `configure` is `failed_precondition` with its text. After any failure the old configuration stays in use and the component stays as healthy as it was.
16. **Health** (`grpc.health.v1.Health/Check`) is NOT_SERVING until the first Configure succeeded, then SERVING while the author's `health` passes. A failing `health` is logged as a warning.
17. **TestConfig** answers with a first step `Config is valid`, then the author's steps. An invalid config is `ok: false` with that one step.
18. **ResolveOptions** without a hook is `unimplemented`.
19. **MigrateConfig** from the current version returns the same bytes. From a newer one it is `failed_precondition`; from an older one without a hook, `unimplemented`; an error from the hook is `failed_precondition`.
20. **Reconcile** without a hook succeeds with no actions.

## Logs

21. One JSON object per line on standard error: `time` (RFC 3339), `level` (`DEBUG`, `INFO`, `WARN`, `ERROR`), `msg`, and the rest as attributes. `KILD_COMPONENT_LOG_LEVEL` (`debug`, `info`, `warn`, `error`; `info` when empty) hides what is below it.

## Stop

22. **Three things ask it to stop:** the end of standard input (the host closed it, or the host died), SIGTERM and SIGINT. When the host died, standard output and standard error are broken pipes: writing to them must neither crash nor stop the component, so `close` still runs.
23. **What happens then:** it takes no new connections, lets calls that are running finish for the grace time (3 seconds by default; the author can change it), cancels what is left, runs `close`, removes its socket and exits with 0. The host kills it after `component.stop.timeout` (5 seconds by default), so the grace time must be shorter.
24. **Nothing holds it up:** not an endless stream, not a handler stuck in blocking code, not a thread the author started. When the grace time and one more second for `close` are over, it exits anyway.

## WebAssembly

A component built for `wasm32-wasip2` and packed with `run.mode: wasm` has the same source, and everything above under `kild.component.v1`, logs and typed errors (9, 10, 13 to 20) holds. The host side of it is `f-wasm component`, and the interface is [`wit/kild-component`](../wit/kild-component/kild-component.wit). Only the Rust SDK has it. What differs:

- **Start (1 to 6).** There is no magic value, protocol list, token, socket or start line: the only one who can call it is the process that holds it. It is ready when it asks for its first call (`next`). `KILD_COMPONENT_INSTANCE` and `KILD_COMPONENT_LOG_LEVEL` are its whole environment, and it has no arguments.
- **One call at a time (12).** The next one waits. While a call runs within its limit, the host counts the component as healthy without asking it.
- **A panic ends the process (8)**, not only the call. That call gets an error with the panic's text, the host starts the component again, and it has lost what it kept in memory. The same happens when a call takes longer than `component.wasm.call_timeout` or the component needs more than `component.wasm.memory`.
- **Messages (11)** are at most `component.wasm.max_message` (4 MiB) in both directions.
- **No streams.** A method that streams answers `unimplemented`.
- **No state folder.** `state_dir` is empty. What must outlast a restart belongs into the configuration, or comes back with `Reconcile`.
- **No signals (22 to 24).** `next` answering "none" is the stop. `close` runs then, for at most one second, and there is no grace time because no call is running. A stop during a call ends both.
- **Logs (21)** go to the host through `log`, at most `component.wasm.log_lines` for each call. What the component prints is logged too: standard output as `info`, standard error as `error`.
- **No runtime, threads, timers or sockets.** A handler waits by calling something that blocks, such as a client for `wasi:http`. One that waits for anything else gets an error that says so.

## Configuration checks

The host checks every configuration against the whole schema before the component sees it. The SDK checks again, so a component also refuses a bad configuration that reaches it another way. Every SDK knows these keywords and gives these answers (`path` is the value's pointer; for `required` and `additionalProperties` it is the object's):

| Code | Message |
|---|---|
| `json` | `config is not valid JSON: ` and the parser's own words |
| `type` | `got string, want object`. The types are `null`, `boolean`, `number`, `string`, `array`, `object`; only the wanted side says `integer`. `2.0` is an integer. A value of the wrong type gets no further checks |
| `required` | `missing property 'name'`, or `missing properties 'name', 'zone'` in the schema's order |
| `additionalProperties` | `additional properties 'foo' not allowed` (also for one), when the schema says `"additionalProperties": false` |
| `enum` | `value must be one of 'a', 'b'`, or `value must be 'a'` for a single value. Strings in single quotes, the rest as JSON |
| `const` | `value must be 'a'` |
| `minimum` | `minimum: got 0, want 1`; the same form for `maximum`, `exclusiveMinimum`, `exclusiveMaximum`, `minLength`, `maxLength` (in characters), `minItems` and `maxItems` (got: the length). Numbers are written plainly: `65535`, `1.5`, `2000000` |

`$ref` to `#/$defs/<name>` is followed. `pattern`, `format`, `multipleOf`, `uniqueItems` and `oneOf` are checked by the host (and the Go SDK) only.

## Where the SDKs differ

| | Go | TypeScript | Rust | Python |
|---|---|---|---|---|
| Client streaming and both ways | yes | no | yes | yes |
| Unix socket on Windows | yes | no: TCP | no: TCP | no: TCP |
| A blocking handler blocks the others, and a stop until the host kills it | no | yes | no | no for `def` handlers, yes for `async def` |

## The component the test drives

Each SDK has one, all with the same behaviour, so one test fits all: `test/sdkcheck/testdata/go`, `sdk/ts/example/check.ts`, `sdk/rust/examples/check.rs`, `sdk/python/tests/check.py`.

- **Info.** id `e/sdk-check`, kind `egress`, version `0.1.0`, display name `SDK check`, config version 2, live reload. Contracts: `egress` with the version in `SDK_CHECK_CONTRACT` (default `1.0`). Instance schema:

  ```json
  {"type": "object", "additionalProperties": false, "required": ["name"], "properties": {
    "name": {"type": "string", "minLength": 2, "maxLength": 20, "default": "check"},
    "port": {"type": "integer", "minimum": 1, "maximum": 65535, "default": 1},
    "mode": {"type": "string", "enum": ["a", "b"], "default": "a"},
    "tags": {"type": "array", "maxItems": 2, "items": {"type": "string"}, "default": []},
    "sub": {"type": "object", "required": ["q"], "properties": {"q": {"type": "string", "default": ""}}}}}
  ```

- **Before it starts**, with `SDK_CHECK_NOISE=line` it prints `hello from the component` on standard output; with `partial` it prints `hello` without an end of line and flushes.
- **configure**: name `reject` fails with `the name reject is reserved`. Otherwise it logs `configured` at info with the attribute `name`, after a `debug` line `configuring`.
- **validate**: name `taken` is a problem at `/name`, message `is taken`, code `unavailable`.
- **test**: name `offline` answers ok false, message `cannot reach it`; otherwise ok true, message `reached`. Always one step `Reach it`.
- **health**: fails with `port 13 is unlucky` when the configured port is 13.
- **resolve_options**: one option whose value is the request's `query`.
- **migrate** from 1: returns `{"name":"migrated"}` with the note `renamed`.
- **reconcile**: one action, `saw <n> bytes`, with n the length of the desired document as it arrived (0 for none).
- **close**: logs `closing` at info, then writes the file `closed` in its state directory. With `SDK_CHECK_CLOSE=hang` it then never returns.
- **`egress.v1 Ensure`** by `project_id`: `panic` crashes the handler; `missing` fails with `not_found` and `no such project`; `block:<ms>` waits that long in **blocking** code (TypeScript: a busy loop), then answers; `wait:<ms>` waits without blocking; `print` prints `noise from a handler` on standard output; `size:<n>` answers a `public_address` of n letters `x`; `name` answers the configured name as `public_address`; anything else answers the length of `project_id` in decimal as `public_address`. The other methods are left out.
- **`buildcache.v1 BlobGet`** by `key.key`: an `info` message first, then: `panic` crashes; `endless` sends a chunk `x` every 50 ms for ever; `<n>` sends n chunks holding `0`, `1`, `2`, …
- **`buildcache.v1 BlobPut`**: answers `info.size`, the sum of the chunks' lengths. **`function.v1 Socket`**: answers every `frame` at once with the same frame, and ends when the caller has closed its side. (Both not in TypeScript.)
