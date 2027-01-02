# kild-tcp

Opens a TCP or UDP port of a Kild service, carried over HTTPS, as a port on this machine. The protocol and the plan are in [docs/31-tcp-over-http-plan.md](../../docs/31-tcp-over-http-plan.md); `kild-tcp help` documents the command.

## Layout

| File | What it does |
|---|---|
| `src/wire.rs` | The protocol's messages, close codes and refusals. Tested against `testdata/protocol.json`, as is `core/tcphttp/wire.go` |
| `src/address.rs` | Reads an address |
| `src/proxy.rs` | Finds the HTTP proxy that leads out |
| `src/net.rs` | TCP, proxy CONNECT, TLS, a small HTTP/1.1 client and the WebSocket upgrade |
| `src/tunnel.rs` | The local port and the connections or datagrams it carries, with a status to follow |
| `src/udp.rs` | UDP: a flow for each program's socket, its queue, and what keeps datagrams fresh on a slow line |
| `src/signin.rs` | The sign-in through the browser (RFC 8628) |
| `src/store.rs` | `config.json` and `tokens.json`, shared by the command and the window, and what is only held in memory |
| `src/update.rs` | The notice that a newer version is out |
| `src/main.rs` | The command |
| `src/window/` | The window, behind the feature `window` |

## Build and test

From the repository's root:

```sh
sh scripts/heavy.sh cargo build --manifest-path tools/kild-tcp/Cargo.toml
sh scripts/heavy.sh cargo test --manifest-path tools/kild-tcp/Cargo.toml
sh scripts/heavy.sh cargo clippy --all-targets --manifest-path tools/kild-tcp/Cargo.toml -- -D warnings
```

`rust-toolchain.toml` pins the compiler, but rustup only looks for it from the current directory up. CI has to run cargo inside `tools/kild-tcp`.

Two variables are read when it is built: `KILD_TCP_VERSION` (absent: `dev`) and `KILD_DOWNLOAD_URL`, where the releases are (absent: it never looks for a newer version).

The tests use 127.0.0.1 and temporary directories only. `KILD_TCP_DIR` moves the files of a build you try out away from your own.

## The window

`kild-tcp-window` lists the addresses, each with a switch. It writes them down only with **Remember addresses** on (`settings.remember`, D405). It is a program of its own, behind the feature `window`, so the command never links FLTK or X11.

| File | What it does |
|---|---|
| `src/window/main.rs` | Starts it, once for each directory of settings, and tells of a crash |
| `src/window/model.rs` | What a row says and offers, port and name checks, the clipboard, springs. No FLTK |
| `src/window/view.rs` | Where everything goes, as lists of things to draw and to click. No FLTK |
| `src/window/work.rs` | What takes time, on tokio: open ports, sign-ins, adding, the files |
| `src/window/paint.rs` | Draws those lists with FLTK, in Kild's colours |
| `src/window/ui.rs` | FLTK's events, the timer, the menus |
| `src/window/system.rs` | Asks the system for dark or light and for reduced motion |

```sh
cd tools/kild-tcp
cargo build --features window-bundled --bin kild-tcp-window   # with cfltk's prebuilt libraries, to try things out
cargo build --features window --bin kild-tcp-window           # compiles FLTK: CMake and a C++ compiler
```

Release builds use `window`. `window-bundled` downloads whatever cfltk's latest GitHub release holds that day, and its build script does so without checking the TLS certificate or a hash.

Compiling FLTK also needs, on Linux, the headers of X11, Xext, Xinerama, Xcursor, Xrender, Xfixes, Xft, fontconfig, pango and cairo; on macOS the Xcode command line tools; on Windows Visual Studio's C++ tools, for arm64 the arm64 ones.

`KILD_TCP_PICTURES=<directory> cargo test --features window-bundled everything_draws` draws every kind of card in memory and keeps the pictures (PPM). No window opens.

### Its settings

Under `window` in `config.json`. The menu at the top right of the window changes most of them; what is written to the file by hand is noticed within a second while an address is on, else when the window gets the focus. A value that makes no sense counts as absent.

| Key | Default | What it does |
|---|---|---|
| `theme` | `"system"` | `"system"`, `"light"` or `"dark"` |
| `motion` | `"system"` | `"system"`, `"full"` or `"reduced"` |
| `on_close` | `"ask"` | Closing it while addresses are on: `"ask"`, `"keep"` (minimise and keep running) or `"quit"` |
| `clipboard` | `true` | Offer a copied Kild address when the window gets the focus. It is only read, never contacted before you say so |
| `refresh` | `1` | Seconds between two looks at the traffic, 0.2 to 60 |
| `width`, `height` | `420`, `540` | Its size, kept when it is closed |

### Keys

| Key | What it does |
|---|---|
| Up, Down, Tab | Move between rows, and between everything in them |
| Space, Enter | Press what has the focus: on a row, its switch |
| Ctrl/Cmd+C, with Shift | Copy the local address, the HTTPS address |
| Ctrl/Cmd+V | Add the address in the clipboard |
| Delete | Remove, after a question |
| F2 | Rename |
| Menu, Shift+F10 | The row's menu |
| Ctrl/Cmd+N, comma, W, Q | The field for a new address, the settings, close, quit |
