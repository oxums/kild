# kild-component

Write [Kild](https://github.com/oxums/kild) components in Python 3.11 or newer. A component is a process that Kild starts. This package does what all of them share, the way the Go SDK (`sdk/go`) does: the start line and the token, serving Connect over HTTP/2, the settings and their checks, health, logs, and a stop that lets running calls end. [BEHAVIOUR.md](https://github.com/oxums/kild/blob/master/sdk/BEHAVIOUR.md) says exactly what.

## Quick start

```sh
kild components new my-egress --lang python
cd my-egress && uv sync
kild conformance uv run main.py
```

That project is [`template/`](https://github.com/oxums/kild/blob/master/sdk/python/template/main.py). The heart of it:

```python
from kild_component import Code, Component, ConnectError, Info, serve
from kild_component.gen.kild.egress.v1.egress_connect import EgressServiceSync
from kild_component.gen.kild.egress.v1.egress_pb import EnsureResponse


class MyEgress(Component):
    info = Info(id="e/my-egress", kind="egress", version="0.1.0", contracts={"egress": ["1.0"]})

    def configure(self, config):
        self.env.log.info("configured", extra={"port": config.get("port")})

    def services(self):
        return [Paths()]


class Paths(EgressServiceSync):
    def ensure(self, request, ctx, /):
        if not request.project_id:
            raise ConnectError(Code.INVALID_ARGUMENT, "project_id is required")
        return EnsureResponse(public_address="203.0.113.7")


serve(MyEgress)
```

[`examples/disk.py`](https://github.com/oxums/kild/blob/master/sdk/python/examples/disk.py) is a bigger one: a storage component with uploads, downloads and an index.

## API

| | |
|---|---|
| `serve(factory)` | Runs the component. `factory` is your class, or a function that gets an `Env`. Call it once, last |
| `Env` | `instance_id`, `state_dir` (kept across restarts; `None` when Kild only asks what the component is), `log` |
| `Info` | Id, kind, version, texts, contracts, `instance_schema` (the settings form, JSON Schema), `config_version`, `live_reload` |
| `Component.configure(config)` | A configuration that passed the checks. Raise to refuse it: the old one stays in use |
| `Component.services()` | Objects of classes that inherit from your kind's service. What you leave out answers `unimplemented` |
| `validate(config, binding)` | Checks the schema cannot express: a list of `Issue(path, message, code)` |
| `test(config)` | The "Test connection" button: a `TestConfigResponse` with its `TestStep`s |
| `resolve_options(request)` | Fills the dropdowns of settings with `x-options`: a list of `Option` |
| `migrate(from_version, config)` | Brings an older configuration to `config_version`: returns it, and notes for the admin |
| `reconcile(desired)` | Runs after every start with what should exist. Returns what it changed |
| `health()` | Raise when something is wrong |
| `close()` | Runs on a stop, after the running calls. It has one second |
| `grace = 3.0` | How many seconds a stop waits for running calls. Keep it below the server's `component.stop.timeout` |
| `threads = 64` | How many calls of `def` handlers run at once |
| `ConnectError(Code.X, "...")` | An error with a code. Any other exception answers `unknown` with its text, and goes to the log |

**`def` or `async def`.** The methods of `Component` may be either. A service comes in two forms: `EgressServiceSync` with `def` methods, each call in a thread of its own, and `EgressService` with `async def`, all in one event loop. Take `Sync` when in doubt. Its calls may block, and need a lock around what they share. A blocking call in an `async def` stops everything, health too. A stream of requests is an iterator, a stream of answers is a generator.

**Fields of a `oneof`** are `Oneof("chunk", b"...")`, and are read with `message.part.field` and `message.part.value`. mypy wants `Oneof[Literal["chunk"], bytes]("chunk", b"...")`.

**Logs.** `env.log` is a normal logger; `extra={...}` becomes attributes. Other loggers and `print` arrive in the component's log view too.

Write error messages that say what happened, why, and how to fix it: Kild shows them as they are.

## Test it

```sh
kild conformance uv run main.py                  # starts it like Kild does and runs every check of its kind
```

## Ship it

`sh pack.sh` in your project writes a `.kpkg` with one zip application for every system. The server needs a Python that is new enough (`run.python` in `manifest.yaml`) and nothing else. Libraries with compiled parts cannot go in; the script names them when there are any.

Python compiles the whole package at every start. That takes about two seconds on a normal computer, and Kild waits ten: import big libraries where you need them, not at the top.

## What differs from Go

- On Windows it listens on TCP (127.0.0.1), because Python has no unix sockets there.
- A `def` handler that blocks holds only its own thread. An `async def` that blocks holds the component.
- The process ends without waiting for threads, and `atexit` functions do not run: put what must happen in `close`.
- `Requirements`, `CheckOnConfigure` and `Crash` of the Go SDK do not exist here.

## Work on this package

```sh
uv sync && uv run pytest                               # in this folder
uv run ruff check && uv run ruff format --check && uv run mypy
KILD_SDK_CHECK=python go test ./test/sdkcheck/         # in the repository: the test all SDKs pass
```

`src/kild_component/gen` is written by `just gen` from `proto/`. `hypercorn` is held at one version because `_h2.py` changes how it handles HTTP/2: read that file before you raise it.
