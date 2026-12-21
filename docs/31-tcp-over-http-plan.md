# kild-tcp-over-http: plan (to be built later)

**Status: planned, not started.** Milestone **P4x**, built in parallel with P3c and P4 ([15-roadmap.md](15-roadmap.md)). Nothing here is built yet; the decision numbers are given when it is built.

## What it is

A service's forwarded TCP ports (the router's TCP and UDP ports, D98) get a button, **Make an HTTP address**, next to each TCP port. It generates an address that carries that port over HTTPS. Anyone allowed in runs a small Rust program, **kild-tcp**, gives it the address, and the port shows up on their own machine as `localhost:<port>`. It works where only outbound HTTPS is allowed, needs no VPN, no SSH and no Kild account setup beyond what the service's access policy asks for.

Typical use: a teammate opens the production database in their SQL client, a contractor reaches a Redis for an afternoon, a game server or MQTT broker is tried from a laptop behind a corporate proxy.

## Owner answers (2026-12-21)

| Question | Answer |
|---|---|
| Who may use an address | The service's access policy (D199). A public service works with the address alone; a protected one makes kild-tcp sign in once through the browser and keep a token |
| What the address looks like | A generated subdomain (`pg-7k2x.tcp.example.com`) when the instance has wildcard DNS for its automatic domains; otherwise a path on the instance's own web address (`https://kild.example.com/tcp/pg-7k2x`) |
| Protocol | Its own minimal protocol, separate from `kild connect`'s HTTP mode: one WebSocket per TCP connection, nothing else |
| Where in the roadmap | P4x. First planned right after P4; since 2026-12-21 built in parallel with P3c and P4 |

## Prior art (research to repeat and deepen at build time)

- Cloudflare Access, `cloudflared access tcp --hostname <h> --url localhost:<port>`: the closest model. A client given a hostname listens on localhost and carries each connection over a WebSocket to the edge; Access policies decide who gets in, with a browser sign-in whose token the client caches. https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/use-cases/ssh/ and https://developers.cloudflare.com/cloudflare-one/applications/non-http/
- wstunnel (Rust, erebe/wstunnel): TCP and UDP over WebSocket and HTTP/2, a reference for the Rust client side (tokio, tungstenite, proxy support). https://github.com/erebe/wstunnel
- websocat (Rust): the plain "one WebSocket per connection" model and its CLI ergonomics. https://github.com/vi/websocat
- chisel (Go) and inlets: TCP over HTTP with a multiplexer, for comparison with the minimal one-WebSocket-per-connection choice.
- RFC 6455 (WebSocket) and RFC 8441 (WebSocket over HTTP/2): the transport; HTTP/2 lets many WebSockets share one TLS connection where the path allows it.
- `fltk` (fltk-rs, MIT, the owner's choice on 2026-12-21 over gpui) for the GUI: https://crates.io/crates/fltk and https://github.com/fltk-rs/fltk-rs. Statically linked FLTK 1.4, no DLLs, a small binary, Rust 1.71 or newer. The `fltk-bundled` feature downloads prebuilt libraries for amd64 Windows and amd64 and arm64 Linux and macOS; other targets (Windows on arm64) build FLTK from source with CMake. On Linux the window needs the X11, pango and cairo libraries, so the CLI must not link them: the GUI is its own cargo feature or binary.

## Design

### Server (Go, in the Kild binary and the routers)

- **A TCP address record** per service port: `id`, the service, the port, the slug (`pg-7k2x`, short and unguessable enough to not be enumerable, but not a secret: access is the policy's job), created by, created at, last used, and an enabled flag. Several addresses per port are allowed (one per teammate, revocable one by one). Staged like other service config? No: like share links (D199), they take effect at once and are audited, because they do not change what runs.
- **Where it answers**: the subdomain on the router, when `routes.domains.auto` has a wildcard base and DNS for it (the DNS provider of D201 can add the record); else the path `/tcp/<slug>` on the instance's web address. The UI shows which one it made and why.
- **The protocol (minimal, per the owner)**: each local TCP connection opens one WebSocket (`GET` with `Upgrade: websocket`, subprotocol `kild-tcp.v1`) to the address. Binary frames carry the bytes both ways. A close frame with a code and a reason ends it: normal close, target not running, access denied, address disabled, idle timeout. No multiplexer, no control channel. Ping every `tcp_http.ping_interval` so proxies keep it open. TCP half-close maps to a small in-band marker (a one-byte binary frame type) so protocols that shut down one direction (some database dumps) keep working; this is the only framing.
- **Auth**: the router runs the service's access policy (the access check of D199/D235) on the upgrade request. A public service needs nothing. A protected one wants a bearer token: kild-tcp gets one through the browser (the same device flow the CLI uses, RFC 8628), scoped to this address's service, lasting `access.session.max_age`. Machine tokens and allowed addresses of the policy work as they do for HTTP.
- **The splice**: after the upgrade, the router (n/caddy in-process; the template routers through the gate hook) dials the service's port on the environment network like the TCP port listener does, with PROXY protocol v2 if the port has it on, and copies bytes. The edge gate's rate limits and the firewall's address rules apply to the upgrade.
- **Accounting**: bytes and connections per address, last used, shown on the button's popover and in the access log (`gate=tcp`), so an admin sees who uses what.
- **Limits as settings**: connections per address, idle timeout, ping interval, max frame size, addresses per service.

### kild-tcp (Rust, new crate in this repo, e.g. `tools/kild-tcp`)

One binary, two faces:

- **CLI**: `kild-tcp <address> [--port 5432] [--bind 127.0.0.1]` listens locally and prints `postgres is on localhost:5432`. `kild-tcp add <address>` saves it; `kild-tcp up` opens every saved one; `kild-tcp login <address>` signs in for a protected service; `kild-tcp ls`, `rm`. Honours `HTTPS_PROXY` and the system proxy, and a custom CA for instances on a private certificate.
- **GUI (`fltk`)**: a small window listing saved addresses, each with an on/off switch, its local port (editable), status (connected, connecting, sign-in needed, target down) and live traffic. Paste an address to add it; sign-in opens the browser. Follows Kild's look (docs/18-ui-design.md) as far as FLTK allows: own-drawn rows and switches with short spring animations on FLTK timers, dark and light. FLTK has no tray icon; one is added only if a small crate does it well on Windows and macOS.
- **Behaviour**: one WebSocket per accepted local connection, opened on demand; reconnects with backoff; a local port already in use is named with the fix (`--port`); errors explain what happened, why and how to fix it, like the rest of Kild.
- **Distribution**: built for Linux, macOS and Windows on amd64 and arm64 by the release workflow, signed (cosign for the archives; code signing for the macOS and Windows GUI when the owner has certificates), published to R2 next to Kild's own files, and offered on the button's popover as a download for the visitor's platform.

### Web

- On the service's ports list (Settings › Networking, where TCP ports live), a **Make an HTTP address** button next to each TCP port, also in the port's context menu. It opens a popover with the address (copy), the one-line command (`kild-tcp <address>`), the download for the visitor's platform, who can use it (the access policy, with a link to the Access section), and the addresses already made with their last use, revoke and disable.
- Confirmation before revoking. Spring animations, no layout shift, as everywhere.

## Edge cases to cover when built

Proxies that strip `Upgrade` (detect and say so), HTTP/1.1-only paths, idle timeouts at Cloudflare and other proxies (ping), the service not running or scaled to zero (wake it like the activator does, or a clear close reason), the access policy changing while connected (close at once), a revoked address, the token expiring mid-connection, many short connections (a database pool opening 20), large transfers, half-close, the router restarting, PROXY protocol on the port, a port that is UDP (not offered: UDP over this is later, via RFC 9298 or a datagram framing), IPv6 localhost, Windows firewall prompts for the local listener, and the instance with no wildcard DNS (path fallback).

## Questions left for build time

- The tray icon: worth a second dependency, or is a window enough?
- Auto-update for kild-tcp (a check against the release bucket like the CLI's self-update), or package managers (Homebrew, winget, Scoop)?
- Should the Go `kild` CLI also open these addresses (`kild tcp <address>`), for people who already have it?
- UDP ports: later through a datagram framing, or not at all?
