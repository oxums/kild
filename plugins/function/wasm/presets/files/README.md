# The files of a compile

`presets.go` writes two Dockerfiles from them. Their scripts run in the builder's container only.

| File | What it does |
|---|---|
| `compile.sh` | Runs a language's script and leaves `app.wasm`, `out` and `code` in `/kild-function`. Looks after the cache mount. |
| `rust/rust.sh`, `go/go.sh`, `javascript/javascript.mjs`, `python/python.py` | One language: packages, compiler, what went wrong. |
| `javascript/runtime.js`, `python/kild.py`, `python/kild_entry.py` | Kild's part of the component: the handlers `fetch`, `scheduled` and `queue`, with the answers of the shims of Source functions. |
| `<language>/starter/` | A new function. Rust's and Go's are also the manifest and lock file of a function that has none. |
| `wit/` | What JavaScript and Python can import. |

## What a script writes

Its output is for people. For `diagnostics.go` it adds lines to `$KILD_DIAGNOSTICS`:

- `kild-diagnostic: {json}`: `message`, `file` (seen from the function's folder), `line` and `column` from 1, `endLine`, `endColumn`, `unit` of the columns (`byte`, `char` or `utf16`), `severity`, `code`, `generated`, and `kind` with `name` for errors that Kild explains itself.
- `kild-folder: <folder>`: where the paths of Go's messages start.
- cargo's own JSON messages, as they are.

A function's code can print such lines too. They are never trusted: a place counts only in a file of the function.
