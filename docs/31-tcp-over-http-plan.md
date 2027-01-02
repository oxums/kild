# kild-tcp-over-http

**Status: built 2026-12-22** as milestone **P4x** ([15-roadmap.md](15-roadmap.md)), decisions D324 to D330 in [01-decisions.md](01-decisions.md). Not yet tried on a real instance. **UDP since 2027-01-02** (D508, D509), see [UDP](#udp-kild-udpv1). The sections up to Web are the plan; "As built" says what differs, and "Protocol" is the reference both sides implement.

## What it is

A service's forwarded ports (the router's TCP and UDP ports, D98) get a button, **Make an HTTP address**, next to each. It generates an address that carries that port over HTTPS. Anyone allowed in runs a small Rust program, **kild-tcp**, gives it the address, and the port shows up on their own machine as `localhost:<port>`. It works where only outbound HTTPS is allowed, needs no VPN, no SSH and no Kild account setup beyond what the service's access policy asks for.

Typical use: a teammate opens the production database in their SQL client, a contractor reaches a Redis for an afternoon, a game server or MQTT broker is tried from a laptop behind a corporate proxy.

## Owner answers (2026-12-21)

| Question | Answer |
|---|---|
| Who may use an address | The service's access policy (D199). A public service works with the address alone; a protected one makes kild-tcp sign in once through the browser and keep a token |
| What the address looks like | A generated subdomain (`pg-7k2x.tcp.example.com`) when the instance has wildcard DNS for its automatic domains; otherwise a path on the instance's own web address (`https://kild.example.com/tcp/pg-7k2x`) |
| Protocol | Its own minimal protocol, separate from `kild connect`'s HTTP mode: one WebSocket per TCP connection, nothing else |
| Where in the roadmap | P4x. First planned right after P4; since 2026-12-21 built in parallel with P3c and P4 |

## Prior art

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
- **GUI (`fltk`)**: a small window listing addresses (saved only when asked, D405), each with an on/off switch, its local port (editable), status (connected, connecting, sign-in needed, target down) and live traffic. Paste an address to add it; sign-in opens the browser. Follows Kild's look (docs/18-ui-design.md) as far as FLTK allows: own-drawn rows and switches with short spring animations on FLTK timers, dark and light. FLTK has no tray icon; one is added only if a small crate does it well on Windows and macOS.
- **Behaviour**: one WebSocket per accepted local connection, opened on demand; reconnects with backoff; a local port already in use is named with the fix (`--port`); errors explain what happened, why and how to fix it, like the rest of Kild.
- **Distribution**: built for Linux, macOS and Windows on amd64 and arm64 by the release workflow, signed (cosign for the archives; code signing for the macOS and Windows GUI when the owner has certificates), published to R2 next to Kild's own files, and offered on the button's popover as a download for the visitor's platform.

### Web

- On the service's ports list (Settings › Networking, where TCP ports live), a **Make an HTTP address** button next to each TCP port, also in the port's context menu. It opens a popover with the address (copy), the one-line command (`kild-tcp <address>`), the download for the visitor's platform, who can use it (the access policy, with a link to the Access section), and the addresses already made with their last use, revoke and disable.
- Confirmation before revoking. Spring animations, no layout shift, as everywhere.

## As built: what differs from the plan

- **The core carries the bytes for both forms**, not the router (D325): one implementation for every router, at the cost that a Kild restart ends open connections.
- **Any address answers under `/tcp/<id>`** on Kild's own address, also one with a host of its own.
- **Kild does not create the wildcard DNS record.** `auto` checks that one resolves; `{slug}` is one label so the usual wildcard covers it.
- **Two programs, not one with two faces** (D329), and no tray icon.
- **Nothing is remembered unless asked** (D405): the window and `kild-tcp <address>` keep addresses and sign-ins in memory only.
- **`kild tcp`** in the Go CLI makes and manages addresses; it does not open them.
- **The switch in the record is `disabled`**, so an address works unless someone switched it off.

**Closing the public port.** An address lives on the port's entry in `config.domains`, so deleting the entry would end the address. `closed: true` on the entry keeps both: `core/deploy/closed_ports.go` takes the route out of the tables after `core/tcphttp` read its endpoints and before the routers get them. The port's state is `closed`. The popover and `kild tcp` offer it; nothing closes without a click.

Where things are: `core/tcphttp` (records, serving, wire, settings), `core/access/tcp.go` (sign-in), `core/api/ops_tcphttp.go`, `cmd/kild/cli_tcp.go`, `web/src/tcphttp`, `tools/kild-tcp`, `scripts/package-kild-tcp.sh`; the user guide is `site/src/content/docs/guides/tcp-over-https.mdx`.

## Protocol: kild-tcp.v1 (as built)

The one place it is written down. `core/tcphttp/wire.go` and `tools/kild-tcp/src/wire.rs` implement it, and both test the same byte fixtures, `tools/kild-tcp/testdata/protocol.json`.

**An address** is an origin with an optional path: `https://<slug>.<base>` or `https://<kild>/tcp/<slug>`. Call that path the base (`""` or `/tcp/<slug>`). `http://` works too, unencrypted.

**The info document.** `GET <base or />` with `Accept: application/json` answers `{"protocol":"kild-tcp.v1","id","name","port","signIn","device"?,"token"?,"state"?,"title"?,"detail"?}`. `port` is the service's own port, the one to open locally. `device` and `token` are paths on the origin, there only when `signIn` is true. `state` is how the service is (D400): `running`, `asleep` (the next connection wakes it), `starting`, `not_listening`, `waking`, `deploying`, `no_replica`, `paused`, `failed`, `crashed` or `stopped`, with `title` and `detail` to show for all but the first two. New states may come: a client shows the title and detail of one it does not know. The three are there only for a request that may connect (send the same `Authorization`), and not at all from an older server. A client whose connection ended with 4002 asks at once, and then again until the state is `running` or `asleep`, waiting 1 s at first and then longer (the first answer may be older than the failure, so a `running` in it does not count); without a `state` only a new connection finds out.

**A connection.** One WebSocket per TCP connection: an HTTP/1.1 upgrade of `<base or />` with `Sec-WebSocket-Protocol: kild-tcp.v1`, `Authorization: Bearer <session or machine token>` when the service asks for a sign-in, and no `Origin` header (a page in a browser always sends one, and is refused). No compression.

**Messages** are binary: a type byte, then the payload.

| Byte | Meaning | Payload |
|---|---|---|
| `0x00` | data: the stream's next bytes | any length, also zero |
| `0x01` | end: no more bytes this way (TCP half-close) | none; with one it is a protocol error |

Anything else (a text message, an empty one, another type) closes with 1002. Both sides accept messages up to 1,048,577 bytes (1 MiB and the type byte) and send far smaller ones (`tcp_http.max_frame`, 64 KiB). Once both sides sent an end, the server closes with 1000. Kild pings; the client answers and may ping too.

**The server upgrades first and dials the service after**, so waking a sleeping service is not cut short by a proxy's timeout. A client may send data at once; it is held until the service answers.

**Close codes**

| Code | Name | Meaning, and what a client does |
|---|---|---|
| 1000 | done | Both directions ended, or the service reset the connection |
| 1002 | protocol | One side did not follow this page |
| 1012 | restarting | Kild is stopping: connect again |
| 4001 | access_denied | The access policy no longer lets this client in: sign in again |
| 4002 | target_down | The service does not answer, or did not wake up |
| 4003 | address_disabled | Switched off or revoked while connected |
| 4004 | idle_timeout | Nothing moved for `tcp_http.idle_timeout` |

The reason is a sentence for people, at most 123 bytes.

**Refusals before the upgrade** are `application/problem+json` with `title`, `status`, `detail` and `code`: 401 `sign_in_required`, 403 `access_denied` or `browser`, 404 `not_found`, 410 `address_disabled`, 426 `upgrade_required`, 429 `too_many_connections` (Retry-After) or `address_full` (UDP: every connection the address may have is open; end a quiet one and try again), 503 `target_down` or `unavailable` (the policy or the record could not be read; Retry-After). A router's own rule or a proxy may answer with any other body: go by the status. Any other answer to an upgrade (a 200, a 400) means something on the way removed the `Upgrade` header.

**Signing in** is the device grant (RFC 8628), form-encoded, at the info document's paths:

1. `POST <device>` with `client_id=kild-tcp`, `name` (this machine's name) and `os`. Answers `device_code`, `user_code` (`XXXX-XXXX`), `verification_uri`, `verification_uri_complete`, `expires_in` and `interval` (seconds). Errors (`{"error","error_description"}`): `not_needed` (the service is public), `unauthorized_client` (the policy only takes machine tokens or addresses), `temporarily_unavailable`.
2. The person opens the page. A client takes only the path and query of `verification_uri_complete` and opens them on the address's own origin, so an answer can't send people elsewhere.
3. `POST <token>` with `grant_type=urn:ietf:params:oauth:grant-type:device_code` and `device_code`, every `interval` seconds. Answers `{"access_token","token_type":"Bearer","expires_in","account"}`, or 400 with `authorization_pending`, `slow_down` (add five seconds to the interval), `access_denied` or `expired_token`.

The token works for this service's addresses only, and as long as the browser's own sign-in (`access.session.max_age`). There is no refresh token: sign in again. A machine token (`kat_…`) goes in the same `Authorization` header.

## UDP: kild-udp.v1

Asked for by the owner on 2027-01-02: "add udp support to kild-tcp". A UDP port gets the same address, info document, sign-in, close codes and refusals. `core/tcphttp/udp.go` and `tools/kild-tcp/src/udp.rs` are the two sides.

**What is different on the wire.** The info document says `"protocol":"kild-udp.v1"`, and so does `Sec-WebSocket-Protocol`. One WebSocket carries the datagrams of one socket of a local program. A message is `0x00` and one whole datagram of 0 to 65,527 bytes; there is no end marker. A longer message closes with 1009, anything else with 1002. 1012 also means "the service moved": connect again. 1000 and 4004 mean that the flow is over, and the next datagram opens another one. `state` can be `asleep` with a `title`: nothing wakes the service.

**Why a WebSocket, and why one per socket.** RFC 9298 (CONNECT-UDP) is the standard, but its datagrams need HTTP/3 to be unreliable: over HTTP/1.1 and HTTP/2 they go over the reliable stream all the same ([RFC 9297 §3](https://www.rfc-editor.org/rfc/rfc9297#section-3)), and neither Cloudflare Tunnel nor Caddy passes CONNECT-UDP on. What is taken from it: a stream per client socket, so the two sides need no table of addresses and an answer can't reach the wrong program; payloads of 0 to 65,527 bytes; and that buffers have to be limited, because one reliable stream inside another multiplies delay ([§5, §6](https://www.rfc-editor.org/rfc/rfc9298#section-5)). Several programs in one WebSocket (chisel does that) would make one slow program delay all.

**Fresh before complete.** In what people report about wstunnel and chisel, UDP over a stream fails in two ways: seconds of delay that never go away after one bad moment, and connections that leak or end with the first error. So:

- Each side keeps datagrams in a queue bounded by bytes (`tcp_http.udp_queue`) and by age (`tcp_http.udp_max_delay`). The oldest go first, and are counted.
- A queue alone is not enough: the buffers of systems and proxies on the way hold megabytes that nobody can take back. So a sender hands over only what the line carries in time. It has one WebSocket ping under way at most; the pong proves that everything before it arrived. Bytes not proven are limited to a window that shrinks when a round trip takes longer than the shortest one plus half the allowed delay, and doubles when it was what held datagrams back. When every round trip took longer than that for 3 seconds, although the window shrank each time, the line itself has become longer, and the shortest of them counts from then on. Not at once: what the other side sends holds up pongs too, so two full directions would take each other for a longer line, and seconds would wait in both ([BBR](https://datatracker.ietf.org/doc/html/draft-ietf-ccwg-bbr-02) keeps its shortest round trip for 10 seconds). Before the first pong nothing is held back.
- Every sender counts only what it dropped itself: Kild on the way to people (shown at the address), kild-tcp on the way to the service (shown in the terminal and the window).

**The local port.** One socket for all programs on 127.0.0.1 and one on ::1; a flow for each source address, answered through the socket it used. A flow ends after `udp_idle` (5 minutes, [RFC 4787 REQ-5](https://www.rfc-editor.org/rfc/rfc4787#section-4.3)). At `max_connections` the one that was quiet the longest makes room, if it was so for a tenth of that time. When its connection breaks, a flow makes another one by itself, and keeps what was sent before the first connection was there. Windows reports an ICMP "port unreachable" at the next receive on a UDP socket (WSAECONNRESET, KB 263823), and neither tokio nor mio switches that off: the loop goes on. Sockets ask for larger buffers, without which macOS sends no datagram over 9,216 bytes.

**The server side.** The socket to the service is connected to one replica's endpoint, which comes from the route table, never from the client: it sends nowhere else and hears nobody else. The source can't be forged, because a WebSocket stands before the first datagram, so there is nothing to amplify for a stranger. Refusals (ICMP) end nothing, since an app that restarts is back in a moment; they mark the port as not listening until somebody answers. When the endpoint leaves the table (a deployment, a move), the connection ends with 1012 and the next one reaches the new place; UDP itself would never notice. `tcp_http.max_connections` and the access policy hold as for TCP.

**Sleep.** UDP wakes nothing that is stopped (D98): the address says "asleep" with what wakes it. A service that is paused instead is woken by the datagram, as on its public port.

**Versions.** A kild-tcp from before this says that the address speaks `kild-udp.v1` and that updating it may help; the server's 426 names the update too. A `kild` or a browser page newer than the server hears that the field `protocol` is unknown, and says to update Kild. A kild-tcp that saved a UDP address and then meets an older server says that Kild is older than the address.

**Closing a UDP port.** `closed: true` works for UDP ports too now. Before, it was refused because only TCP ports had addresses.

**Known limits.** Each socket costs a handshake, so a program that opens a new one for every question (most DNS clients) pays a few round trips each time. With several replicas a new connection may reach another one. Kubernetes carries no UDP. Delay under loss stays that of TCP. What the service sends keeps a flow alive too, so one whose program is gone ends only when the service stops sending.

| Case | Test |
|---|---|
| Empty and largest datagrams, many at once, one too long for IPv4; messages that are none | `TestDatagramsStayWhole`, `TestProtocolFixtures`; `each_program_gets_its_own_datagrams_whole`, `fixtures` (wire.rs) |
| The app restarts on its port; the service moves, or is stopped for its sleep | `TestDatagramsFollowTheService`; `a_program_does_not_notice_that_its_connection_ended`, `datagrams_do_not_wake_the_service` |
| A TCP and a UDP port of one number, in an address, in a record from before UDP, and when one of them is closed | `TestTCPAndUDPPortOfOneNumber`, `TestClosingAPortKeepsTheOtherOfItsNumber` (core/deploy) |
| A kild-tcp or a Kild from before UDP; a UDP address that was saved as a TCP one | `TestTCPAndUDPPortOfOneNumber`; `an_older_kild_and_a_udp_address`, `a_udp_port_that_was_saved_as_tcp` |
| A line that takes less than is sent: the newest arrive, in order, and the dropped ones are counted once | `TestASlowClientGetsTheNewest`; `a_stuck_line_drops_the_oldest_and_counts_them` |
| A line that is stuck for seconds and comes back | `TestALongWriteLosesNoPing` |
| A line that becomes longer for good, and two full directions that only look like it | `TestPaceFindsALongerLine`; `only_a_lasting_delay_is_a_longer_line` (udp.rs) |
| More sockets than allowed, also at the same moment; what waits in a connection that makes room; a rate limit, which costs no connection | `TestUDPAccess`; `the_quietest_program_makes_room`, `only_a_full_address_costs_a_quiet_connection`, `a_flow_that_makes_room_stays_over` (udp.rs) |
| A command that names no port, where a service has a TCP and a UDP one | `TestTheOnlyTCPPortNeedsNoName` (cmd/kild) |
| The policy changes, the address is revoked while its client reads nothing, nothing moves, the port is removed | `TestUDPAccess`, `TestASlowClientGetsTheNewest` |
| The first datagram, sent before there is a connection | `the_one_question_waits_for_the_connection` |
| A program that left before its answer came (WSAECONNRESET) | `a_program_that_left_stops_nothing` |
| Local port in use, and free again on stop | `stopping_frees_a_udp_port` |

Not pinned: how late datagrams get on a real slow line, which was measured by hand, and a home router between kild-tcp and its program.

## Edge cases and the tests that pin them

Go tests are in `core/tcphttp` unless named otherwise, Rust ones in `tools/kild-tcp/tests/tunnel.rs`.

| Case | Test |
|---|---|
| Half-close either way, large transfers, fragmented messages, many short connections | `TestCarriesBothWaysAndHalfCloses`; `bytes_both_ways`, `half_close_by_the_program`, `half_close_by_the_service`, `fragments_and_pings`, `twenty_at_once` |
| Bad, empty, text or oversized messages | `TestProtocolFixtures`, `TestBadMessagesEndTheConnection`; `a_message_that_breaks_the_protocol` |
| A proxy strips `Upgrade` or answers itself | `TestRefusals`; `refusals` |
| Idle connections; proxies that drop quiet ones; a dead path | `TestIdleConnectionsClose`; `fragments_and_pings`, `a_dead_path_is_noticed` |
| The service is down, asleep, not deployed, or Kild is only starting; PROXY protocol | `TestServiceSide`, `TestStartingIsNotTheServicesFault`; `closes`, `a_connection_waits_out_a_short_outage` |
| The policy changes, the token is deleted, everyone is signed out, or the person leaves while connected | `TestAccessPolicy`, `TestLeavingTheProjectEndsConnections`; `an_ended_session_asks_again` |
| Switched off or revoked, also while the service is dialed | `TestSwitchingOffAndRevokingCloseAtOnce` |
| The policy changes between the check and the connection being listed; many connections checked again at once | `TestPolicyChangeWhileOpening`, `TestRecheckAsksOnce` |
| Someone gives a service the host of an address, to be sent its clients' sign-ins | `TestTCPAddressHostsAreTaken`, `TestRoutes` |
| Pages on Kild's own origin: only the sign-in, never the challenge widget | `TestOnlySignInPagesOnKildsOrigin` |
| Databases with a policy and machine tokens of their own | `TestDatabaseAccessGuardsItsTCPAddress` |
| A stranger starts sign-ins from many addresses of one IPv6 network | `TestWaitingSignInsPerNetwork` |
| A route table built only to look at; addresses that can't be read | `TestLookingAtRoutesChangesNothing`, `TestRoutes` |
| Sign-in: denied, expired, asked too often, another service's token, answers that lead elsewhere | `TestDeviceSignIn`; `the_whole_sign_in`, `a_denied_and_a_cancelled_sign_in`, `the_page_stays_on_the_address` |
| Kild restarts; a router reloads | `TestRestartClosesWithCode`, `TestCoreStreamSurvivesReload` (n/caddy); `a_restart_passes_by_itself` |
| Ports not deployed, a UDP port with the number of a TCP one, no wildcard record, limits under concurrent creates, deleted environments and services | `TestCreate`, `TestLimitHoldsUnderConcurrentCreates`, `TestDeletedEnvironmentsLeaveNoAddresses`, `TestDeletedServices` |
| Usage of a connection open for days; a pool opening 20 | `TestUsageOfAnOpenConnectionIsCountedOnce`, `TestManyConnectionsAreOneLiveUpdate` |
| Local port in use or in a reserved range, IPv6 localhost, port freed on stop | `a_port_in_use`, `stopping_frees_the_port`, `a_port_opens_again_after_plain_closes` |
| Proxies with a password, 407, NTLM; private, wrong or expired certificates | `through_a_proxy`, `proxies_that_refuse`, `certificates` |

Not pinned: Windows' firewall prompt (127.0.0.1 raises none), and sleep and wake, which the client meets as an outage.

## The build-time questions

- **Tray icon:** no; a window that can minimise (D329).
- **Updates:** a notice only. Homebrew, winget and Scoop are open.
- **Opening addresses with the Go `kild` CLI:** not now.
- **UDP:** first not; since 2027-01-02 as [above](#udp-kild-udpv1).
