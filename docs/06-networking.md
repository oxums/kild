# Networking

## Ownership

The platform owns the network. Backends only attach workloads to it. This is the largest departure from the brief, and the reason is simple: services in one project must reach each other by name whether they are a container, a gVisor sandbox or a microVM, on this node or another.

| Owned by the network component (`net/*`, in the agent) | Owned by a backend |
|---|---|
| Address allocation | Placing the workload into the namespace or onto the tap device it is handed |
| One bridge per environment per node | Declaring `network: netns | tap | foreign` |
| The namespace and veth pair for each workload | |
| Firewall rules, in Kild's own nftables table | |
| The embedded DNS server | |
| Host-port forwarding | |
| The WireGuard mesh between nodes | |
| The hook egress components attach to | |

There is one active network component per node. The default is `net/bridge`.

## How each backend attaches

| Backend | Attachment |
|---|---|
| `c/container`, `c/gvisor` | The prepared namespace path is passed in the runtime spec |
| `c/kvm` | Incus makes a tap, and the agent moves it into the prepared namespace after every start of the machine. The same `netdev` rules join it to the veth. Until it is moved, a rule in the host's namespace drops everything from it. The guest asks for its address with DHCP, which the agent answers on that tap only, or gets it through cloud-init (`staticAddress`) |
| `c/microvm` | The VM monitor starts inside the prepared namespace; nftables forwards frames between the veth and the tap (table `netdev kild_vm`) and drops what does not come from the VM's own MAC and addresses; the guest gets its addresses at boot |
| `c/kubernetes` | `foreign`: the cluster keeps its own networking and DNS, and private names work inside an environment's namespace. Kild's router reaches a replica through the backend's `PortForward` and a listener on the loopback (`core/deploy/foreign.go`, D365). Private names do not cross between the cluster and Kild's own machines |

## Addresses

- **IPv6**: one random unique-local `/48` per installation, subdivided by environment, node and workload.
- **IPv4**: each environment-and-node pair gets a `/24` from a configurable private pool. The pool avoids the ranges Tailscale and Docker use, is checked for collisions with the host's LAN, and can be changed.
- **Dual-stack from the start.** Railway launched IPv6-only and had to add IPv4 because many apps listen on `0.0.0.0` only. As built, containers get IPv6 only with `network.ipv6` on, for the same reason seen from the other side (D353).

The scheme is fixed in P1 so multi-node needs no renumbering. It should be prototyped before it is frozen.

## Isolation

- Each environment has its own bridge. Forwarding between bridges is dropped.
- Environments cannot reach each other by default, even in the same project. Projects are always isolated from each other.
- **"Reachable from other environments"** (D14) is a per-project flag, off by default. When it is on, forwarding is allowed between that project's environment networks, and a workload can reach a service in a sibling environment by the name `<environment>.<service>.internal`. Nothing changes for other projects. Environments created from fork pull requests are never included, in either direction. Turning the flag on or off is a staged change and is written to the audit log.
- Across nodes, the receiving node checks source and destination prefixes. How, and against whom, is in [The network between nodes](#the-network-between-nodes-d353).
- Default-deny from every workload network to the host, the control-plane ports, component sockets, the agent API, cloud metadata addresses and the host's LAN. These rules live in the core's table, where no component can remove them.
- Private networking is not available during builds.

## DNS

The agent runs a resolver on each environment's gateway address. It identifies the environment from the source address, so the same name resolves differently per environment.

| Name | Answer |
|---|---|
| `<service>.internal` | A and AAAA records of healthy replicas, shuffled, short TTL |
| `<n>.<service>.internal` | One replica. `<n>` is a number |
| `<environment>.<service>.internal` | The same service in a sibling environment, only when the project's "Reachable from other environments" flag is on. Environment names must contain a letter, so this never clashes with a replica number |
| SRV records | Ports |
| Anything else | Forwarded upstream, where an egress component may intercept |

Replicas leave the answer as soon as they start draining. No search domains are injected, to stay compatible with musl-based images.

## Ingress (`n/*`)

Two roles under one kind:

- **Router**: matches routes, terminates TLS, applies middleware, writes access logs. The built-in router is Caddy embedded in the server. `n/nginx`, `n/traefik` and `n/envoy` are alternative routers generated from a template folder the admin can edit.
- **Exposure**: how traffic reaches a router. `n/regular` binds public ports and runs ACME. `n/cf` runs `cloudflared` pointed at the router. `n/ts` asks the host's own tailscaled to serve names that forward to the router (D109).

Only one process can own ports 80 and 443 on a node, so several exposures share one router.

### Router contract

The core pushes a full, versioned snapshot of desired routes. The router replies with the generation it applied and per-route conditions, and streams access logs in one fixed schema.

- **HTTP routes**: host or wildcard, path prefix, upstream endpoints, TLS policy (`auto`, `dns01:<provider>`, `on-demand`, `provided`, `off`), headers, timeouts, WebSockets, sticky sessions, basic auth, redirects, rate limits.
- **Endpoints** are `active`, `draining(deadline)` or `activator`. Health comes from the backend; the router only does passive ejection.
- **L4 routes**: TCP or UDP port to endpoints, and TLS passthrough by server name.
- **Status per route**: certificate ready, upstream healthy, exposed with its public URL, or an error.

Endpoint changes do not reload the built-in router: a custom upstream source reads endpoints from memory.

A snapshot is applied as far as it can be (D78): a route that is invalid or conflicts (a bad host, two routes on one public port, a port already in use) is dropped and reported as an `ERROR` status with what, why and how to fix, and the rest is served. TCP/UDP listeners follow the snapshot even when Caddy fails to load it, and the router's health does not depend on its last load, so a bad route never takes every route down through a restart. The deploy engine keeps each resource's route errors, returns them as `routeErrors` on the resource view and publishes `routes.status` (`{resourceId, errors: [{kind, port, message}]}`, an empty list when they clear) on the environment topic; the service's Networking row and its canvas card show them.

TCP/UDP addresses are shown as `<host>:<public port>`. `*.localhost` names resolve only in browsers (RFC 6761), so on a `.localhost` base the host is `localhost`; `ui.forms.domains.tcp_host` sets another (the server's IP, or a DNS name that points at it). `KILD_TCP_PROXY_DOMAIN` follows the same rule.

### Exposures

| Component | Notes |
|---|---|
| `n/regular` (P1) | Public IPv4 and IPv6. ACME over HTTP-01 and TLS-ALPN-01; DNS-01 for wildcards. On-demand TLS is always gated by an "is this a domain I know?" check. Certificates are persisted so restarts never hit rate limits |
| `n/cf` (P3) | Tunnel configuration is managed remotely through the API. Generated names are flat (`svc-env.example.com`), because free Cloudflare certificates cover one subdomain level. A zone-scoped token; the apex and any name outside the configured base are refused; only records Kild created are touched; one record per hostname, or with `wildcard` set (D126) one proxied `*` record and one tunnel rule for every name one label under it. With `dnsFree` (D137, "I made the * record myself") Kild writes no DNS at all: the admin makes the `*` record, Kild checks it when the token can read DNS, publishes only names under the wildcard, and the token needs only Account → Cloudflare Tunnel → Edit. Raw TCP is reported as unsupported |
| `n/ts` (P3) | Uses the host's own Tailscale (D109): `tailscale serve` for the machine's name, Tailscale Services for other names on the same machine, defined through the Tailscale API when an OAuth client or API key is set (D126). Funnel is admin-only and works for the machine's name only |

### Automatic domains

A fresh install with no domain gets working URLs: wildcard-DNS names based on the public IP (sslip.io style) on public installs, or `ts.net` names on Tailscale. Shared wildcard-DNS services share certificate rate limits across all their users, so the wizard encourages adding a real domain early.

### Wake on request and zero-downtime switching

When a route has no ready endpoint, its upstream is the core's **activator**. It holds the request in a bounded queue, asks the backend to start the workload, waits for health, then forwards. This works behind any router and avoids the 502 Railway returns on a cold start.

Switching deployments: the new one passes health, is added as `active`, the old one becomes `draining` after the overlap window, and is removed at its deadline. WebSockets get an explicit drain deadline so old deployments can exit.

One name has one route. The version that serves makes the routes of its service (its domains, ports and settings), and a version on its way out only adds its endpoints to those that have a host of its own, with the port it listens on for that host. So a domain can change its port, or two domains can swap theirs, without a request going to the wrong place, and no router gets two routes for one host (nginx refuses such a table, Caddy takes the first). Where the versions disagree on which hosts share a port, the route is split for that time (its parts have a `+` behind their id). A domain the new version no longer has ends at the switch; during a release it stays with the version that has it. A name or public port that moved to another service goes to that one as soon as it serves (of two services that serve it, the newer deployment has it; a release that is not through yet does not take a name from another service), and a public TCP or UDP port that was taken away stays open, for the connections on it, until the old version is gone. Kubernetes makes the same choice: an endpoint that stops gets traffic only when no other is left (KEP-1669).

### Router pages: building, deploy failed, crashed, paused, not responding, starting, maintenance, not found (D86, D127)

While a service cannot answer, the router serves a page instead of a bare error. All of Kild's built-in pages share one design (the owner's Figma frame "Kild/Building"): the Kild sphere and a big title in Cal Sans on near-black, the explanation in muted text, and at the bottom left a countdown ("Retrying in 5s", the number in the accent colour) above the status and request id. Each page is self-contained (a 3 KB subset of the font and a 192 px WebP logo inlined, about 15 KB), so it loads with no further request. Reduced motion stops the slowly turning sphere and the springy title swap.

| Page | When | Status | Title |
|---|---|---|---|
| Building | Nothing of the service serves and a deployment is on its way: queued or waiting (Waiting), building (Building), pulling and starting (Deploying). Only when `router.pages.building` (per environment, project, workspace or instance; on by default) or the service's own `config.buildingPage` (Router tab: Project, On, Off) allows it | 503 | `{{state}}` |
| Deploy failed | Nothing serves, nothing is on its way, and the service's newest deployment failed (a failed first deploy, say). No countdown unless `router.pages.failed_retry` is set | 503, no Retry-After | Deploy failed |
| Crashed | Nothing serves, nothing is on its way, and the service's newest deployment crashed: it exited while starting, or its restart policy gave up (D127). Counts down `router.pages.crashed_retry` (30 s; 0: none) | 503, no Retry-After | Crashed |
| Paused | The service was paused by hand (D128): its replicas are stopped and nothing wakes it, until its owner resumes it. Counts down `router.pages.paused_retry` (30 s; 0: none) | 503, no Retry-After | Paused |
| Starting | The route has no endpoint, nothing is on its way and the last deploy did not fail | 503 | Starting |
| Not responding | The app refused the connection or timed out, or (Caddy) answered 502 itself: browsers get the page instead of the app's body, as Cloudflare does for an origin's 502; scripts get the app's response unchanged | 502/504 | The status code (`{{status}}`) |
| Starting | A browser opened a sleeping service and it was not up after `deploy.sleep.page_after` (5 s). Says what the wake waits for and loads again like the building page (D373, below); when the wake fails it says why and stops | 503, no-store | Starting, Still asleep |
| Maintenance | Maintenance mode is on | 503 | Under maintenance |
| Offline | A sandbox's exposed port while the sandbox is paused (D126) | 503 | Offline |
| Not found | No route claims the host (served by the router itself, not customisable) | 404 | Not found |

- **Retrying.** Pages count down from their Retry-After and at 0 fetch themselves again: the same kind of page swaps its title and text in place (Building → Deploying without a flash) and counts down again; anything else (the app is back, or another page) replaces it with a GET. Without scripts a meta refresh reloads. `router.pages.deploying_retry` (5 s) for building, starting and waking, `router.pages.error_retry` (10 s) for not responding, the maintenance Retry-After for maintenance; `router.pages.auto_retry` turns the countdown off for every page but Building. `router.pages.accent` colours the countdown.
- **Pages are for browsers** (owner's answer 2026-12-15). A request gets a page, built-in or custom, only when it is a browser loading a page: `core/router.IsBrowser` (a `Mozilla/` User-Agent that is no bot, crawler, link preview, uptime checker, headless browser or HTTP library such as curl, wget, python-requests, Go-http-client, okhttp, axios, node-fetch or Postman, and an `Accept` naming `text/html`). The routers match the same RE2 patterns (`BrowserUA`, `NotBrowserUA`; Caddy's `header_regexp`). Every other request gets what it would get with no page: the proxy's own error (status, empty body) for not responding and waking; for maintenance, building, starting and deploy failed a plain `503` (with `Retry-After`, except deploy failed) whose body is JSON when `Accept` names JSON (`{"error":"not_ready","state":"building","retryAfter":5}`, `{"error":"maintenance",…}`, `{"error":"deploy_failed"}`, `{"error":"crashed"}`, `{"error":"paused"}`) and one line of text otherwise; for not found a plain 404. `router.pages.browsers_only` off: any request whose `Accept` names `text/html` gets the page. Always `Cache-Control: no-store` (RFC 9110 §15.6.4, §10.2.3, §12.5.1), so no cache keeps a page once the app is up.
- **A failed deploy** leaves nothing on its way: the building page goes. If nothing serves and the newest deployment failed, the domains show Deploy failed (the route tables keep, for such a service still in its environment, a route without endpoints from that deployment); a later deploy brings back Building. A crashed one (D127) does the same with the Crashed page: before, its host lost its route, so `http://` got the router's catch-all and `https://` a TLS alert (no certificate for an unrouted name).
- **Template routers** (n/nginx, n/traefik, n/envoy) send a route with no endpoints to the decision service, which answers with the same page as n/caddy (building, deploy failed, crashed, paused or starting; the same JSON and text to programs). Before D127 they answered a bare 503.
- **Routes for deployments on their way.** The route tables include, for each service nothing serves, its deployment furthest along the pipeline, as an HTTP route without endpoints (no TCP/UDP ports until it serves), so the router can answer for its domains and get their certificates early. Every deployment created or moved resyncs the routes (an `AfterCommit` hook on `deployment.created` and `deployment.state`).
- **Table size.** A route carries only the pages it can serve now: Not responding always; Starting when it has no endpoints (or route rules to another service), Waking while asleep, Maintenance while on, Building while a deployment is on its way, Deploy failed, Crashed or Paused in `failed_html` with `failed_state` saying which.
- **The page of a waking service** (D373, `core/activator/page.go`). The activator holds a page load until the wake is `deploy.sleep.page_after` old, then answers with the building page's design, title "Starting" and one sentence: waiting for a machine, pulling the image (how much of it), starting, or getting ready, and how long it usually takes. The page counts down from `router.pages.deploying_retry` and asks for its own address again, the same way in, so access, maintenance and the WAF are checked first each time. While the wake runs that is answered at once and starts nothing. Everything that is no page load is held for `deploy.sleep.wake_timeout` and then gets a plain 503 with `Retry-After`. A page load is a GET without a body from a browser with `Sec-Fetch-Dest: document` (or none), or exactly `Accept: text/html`, which is what Kild's page sends; htmx and Turbo send more and are held. When the wake failed the page is "Still asleep" with a sentence for visitors, without a countdown; a person whom Kild Access signed in with their account and who may read the service also gets a link to the deploy logs. No page names a setting, an image or a log line. A custom Waking page gets a `<meta http-equiv="refresh">` when it has none. A form that waited in vain gets a page without a countdown, because loading it again would send the form again. `router.pages.browsers_only` does not change any of this.
- **Custom pages.** A project (Certificates and pages) or a service (Router tab) can set its own HTML for every page but Not found, `errorPages.building`, `errorPages.failed`, `errorPages.crashed` and `errorPages.paused` included, with the placeholders `{{service}}`, `{{retry_after}}`, `{{state}}` (Waiting, Building, Deploying; Starting on the starting page, Deploy failed, Crashed and Paused on theirs), `{{accent}}`, `{{status}}` and `{{request_id}}`. "Start from Kild's page" copies the built-in one; the preview shows it with sample values.
- **A paused service** (`pauseWhenSleeping`, D466) sleeps with its container frozen. Its routes go to the activator as always. What comes past the router reaches the container itself: private callers, connections that were open before, and its public UDP ports. The kernel accepts them and keeps their data, and nobody answers. So the engine asks the backend every `deploy.sleep.pause_check` (1 s) who waits, and wakes the service. A stopped one can wake only through the router.

Sources: RFC 9110 (503 + Retry-After, Accept), [Render's free instances](https://render.com/docs/free) (an interstitial loading page for browsers while a service spins up), [Fly.io autostart](https://fly.io/docs/reference/fly-proxy-autostop-autostart/) (the proxy holds the request until the machine is healthy; Kild's activator does the same for sleeping services).

### Sandbox ports (D119)

A sandbox's port gets `https://<port>-<sandbox>.<ui.forms.domains.base>` (`sandbox.ports.host_pattern`) in real time: the API stores it on the sandbox record and runs a route sync before answering. Route tables stay computed from the database; `deploy.SandboxRoutes` adds the running sandboxes' ports after the services' (a service keeps a host it routes), with the sandbox's network address as the endpoint, so pause, resume, delete and restarts converge without extra bookkeeping. Private ports (the default) carry router rules that answer 401 unless the `X-Kild-Access-Token` header, the `kild_sandbox` cookie or `?kild_token=` (which also sets the cookie) holds the sandbox's token. Custom domains are checked and certified like a service's (`dns_target` is the generated host). The router must reach the sandbox network (`sbx-<env>`, or the environment's for `private`).

Since D126 the host comes from the port's publisher (`via`, else `net.publish.sandbox_ports`, else `net.publish.via`): under `ui.forms.domains.base` on the router, under an `n/cf` wildcard through Cloudflare Tunnel (refused when the `n/cf` has no wildcard: one record per port would fill a Free zone's 200), or a Tailscale Service on the tailnet. Exposing a port again with another `via` moves it. A paused sandbox's ports keep their routes with no endpoints, so the router answers the Offline page and the tunnels keep the name; resuming brings the endpoint back.

### Publishing (D126)

Where Kild makes a new generated name decides how it is published. A **publisher** is the router (names under `ui.forms.domains.base`), an `n/cf` with a `wildcard` such as `*.apps.example.com` (names under it, through Cloudflare Tunnel) or an `n/ts` (names `<label>.<tailnet>.ts.net`, each a Tailscale Service). The Generate split button and the domain add form pick it per domain, defaulting to `net.publish.via`; sandbox ports default to `net.publish.sandbox_ports` per project or environment.

- **Routing follows the host.** After every route builder (services, functions, sandbox ports, rules and pages) the deploy engine's claim pass moves each host exactly one label under an enabled exposure's base to a TLS-off exposure route (`<route id>:x:<exposure>`), which `exposeRoutes` hands to the exposure. Old names under a base that is now tunnelled move without a document change; names elsewhere stay where their DNS points. Custom domains stay on the router.
- **Cloudflare wildcard.** One proxied `*.<base>` CNAME and one ingress rule (after other names, before the 404 catch-all) serve every name, so a new name needs no Cloudflare call. Kild's old per-name records under the base are deleted after the wildcard exists. A `*` record Kild didn't make is replaced only from a confirm dialog that shows it; until then each name gets its own exact record (they win over a wildcard). A wildcard deeper than the zone needs an active certificate pack covering it (Advanced Certificate Manager), or the "I have a certificate" override when the token can't read packs.
- **Tailscale Services.** `n/ts` defines each Service through the Tailscale API (OAuth client or API key; scopes `services`, `devices:core`, `policy_file:read`), on a tagged host, and reports a missing approval with the `autoApprovers.services` snippet. New Services are counted against Let's Encrypt's 50 certificates per week per tailnet: a warning at `certificateWarn`, new names refused at `certificatesPerWeek` with when the next slot frees.
- **Exposure-only guard.** `net.publish.exposure_only` (on) puts the rule `kild-exposure-only` first on every exposure route: 421 unless the connection comes from `net.publish.exposure_sources` (loopback by default) and carries the token of the route's own exposure (D140). A `kild-exposure-strip` rule then removes the token before the service.
- **Origin fronts (D140).** cloudflared and tailscaled don't reach the router directly: each n/cf and n/ts runs an origin front (`plugins/ingress/internal/front`, the instance's `originListen`, a free loopback port kept across restarts) that answers only its own hosts and connector addresses (n/cf `originSources`, for a cloudflared on another machine), reads the visitor's address only from its own connector (`CF-Connecting-IP`; tailscaled's `X-Forwarded-For`), and forwards to `routerUrl` with `X-Kild-Exposure: <token>` (HMAC of the exposure id under `net.publish.exposure_key`, sent to the exposure in `RouteSnapshot.exposure_token`) and `X-Kild-Client-Ip`. So a Cloudflare name sent through `tailscale serve` is refused, and tailnet visitors keep their address. **What visitors see there**: Kild's page (`router.FrontMessage`; plain text to programs) with a line for the owner that links the guide: "Not found" (421) for a name nobody publishes, "Not a site" (421) for the name of a public TCP or UDP port, which the core names to every exposure as an L4 route without a resource, "Starting" and "Not responding" (503, not 502, which Cloudflare replaces with a page of its own; looks again after `pageRetrySeconds`), and 403 for a connection from elsewhere. A name that arrives is not passed on because it arrived: web domains under the wildcard are the tunnel's already (`claimRoutes`), and the rest may be meant for the tailnet, another tunnel or the local network, which the router cannot tell apart from here.
- **The visitor's address for services (D142).** With `net.publish.pass_visitor` (on), every exposure route but Kild's own carries its exposure's token (`HttpRoute.exposure_token`). n/caddy keeps the peer's address and scheme in vars, overwrites them with `X-Kild-Client-Ip` and `X-Forwarded-Proto` (http or https) only when `X-Kild-Exposure` equals that token, and sends them to the upstream with `header_up` as `X-Forwarded-For`, `X-Real-IP` and `X-Forwarded-Proto`, deleting `X-Kild-Client-Ip` and `X-Kild-Exposure`. Envoy, nginx and Traefik don't read the field yet: services behind them see the front (`127.0.0.1`) and `X-Kild-Client-Ip`.
- **Where a slow request's time goes (D168).** Answers carry `Server-Timing` entries from each Kild hop (`kild-front`, `kild-router`, `kild-upstream`, `kild-wake`, `kild-gw`, `kild-fn`), durations only, on by default (`net.server_timing` per instance, workspace, project or environment; `serverTiming` on n/caddy, n/cf and n/ts). The client's time minus `kild-front` is the tunnel and Cloudflare. n/cf passes `protocol` (auto, quic, http2), `edgeIpVersion` (4), `region` and `cloudflaredLogLevel` to cloudflared as `TUNNEL_*` variables, reads its connections and edge locations from its log, scrapes its QUIC round trip and packet loss from its metrics endpoint every `statusMillis`, shows them in Publishing, and warns past `rttWarnMillis` (150 ms) that http2 is worth a try. Origin fronts keep their own pool to the router (`originKeepAliveConnections` 100, `originKeepAliveSeconds` 90). `http2Origin` stays off: the origin is plain HTTP on loopback. The docs site's guide "Slow requests behind Cloudflare Tunnel" has the measurement plan.
- **Moving names.** Settings › Networking › Publishing shows how many generated domains are still on another base; Move stages the rewrite (same first label) in your draft of each environment (`POST /v1/publishing/migrate`).
- **API.** `GET /v1/publishing` (publishers, bases, problems), `POST /v1/publishing/check` (a dry run through the component's Test), `PUT /v1/publishing` (create an exposure, set its wildcard, set the defaults at a scope; audited `publishing.set`).
- **Kild itself through a tunnel (D138).** `net.publish.kild.hosts` (`<exposure id>=<name>, …`; Settings › Networking › Publishing › "Kild itself", or `PUT /v1/publishing/kild`, which checks the name and needs `confirm`) serves Kild's own dashboard and API at a name through an `n/cf` or `n/ts`. It is one more exposure route on the default router (`kild:x:<exposure>`, with the exposure-only guard) whose endpoint is the **tunnel door**, a loopback listener of the API server (`net.publish.kild.bind`). The door answers only those names with their exposure's token (D140); there requests count as HTTPS (Secure `__Host-` cookie) and take the client address from `X-Kild-Client-Ip` (the front read it from `CF-Connecting-IP` or tailscaled's `X-Forwarded-For`); the main listener never reads those headers. CLI: `kild publish kild`. `server.public_url` is changed only on request ("Use in links"), since TCP addresses and the S3 endpoint follow it too.
- **Router rules to functions.** A `route` rule may target an isolate function: the target sets `X-Kild-Function` (routers replace a client's value) and the function gateway accepts the hosts whose rules route there.

### TCP and UDP ports

A service's Domains settings can publish a TCP or UDP port (`domains[]` of kind `tcp`/`udp`, at most `ui.forms.domains.max_tcp`). A public port is allocated from the pool (`ui.forms.domains.tcp_port_min`–`tcp_port_max`, 10000–32767 by default: under Linux's ephemeral range 32768–60999), kept sticky per service, and checked at staging against other services' ports and programs on the host (both address families), then again at apply against ports another environment applied meanwhile (409 `port_taken`). D98.

**Which port of the service.** Every form that takes one offers those the service has (D507): what listens in its running replicas, read from `/proc/<pid>/net` by the container backend (`ListPorts`), what its image exposes, `PORT`, its template and its engine. `GET /v1/resources/{id}/ports/suggested` (`core/api/ops_ports_suggest.go`) gives them and the one to fill in. Web domains use the same.

- **How it is served.** The router (`n/caddy`) listens on the port and splices each connection or UDP session to a replica in userspace; it is not destination NAT, so the app sees the router's address. A TCP port can turn on `proxyProtocol`: each connection starts with a PROXY protocol v2 header carrying the client's address (the app must expect it). Real DNAT is a follow-up.
- **Both stacks.** Wildcard listeners open two sockets, `0.0.0.0:p` and `[::]:p` (IPv6-only), via `core/netx`. One dual-stack socket is reachable from Windows only at `::1` under WSL2's NAT relay. WSL NAT mode does not forward UDP at all: doctor `host.wsl.networking` and the port row say so and give the fix (`networkingMode=mirrored` in `.wslconfig`, then `wsl --shutdown`).
- **State.** The router reports per port (`RouteStatus.l4`): listening addresses, replicas, last failed and last good connection, counters. Kild turns it into listening, no replica, asleep (UDP of a sleeping service), starting (the app does not listen yet, D400), refusing (it does not listen within its health check timeout, stopped listening, or refused the last connection, e.g. it listens on 127.0.0.1), proxied (nobody can connect by its name, below), closed (on purpose, [31](31-tcp-over-http-plan.md); its name is not looked up and its records keep their proxy) or error (port in use, no privilege, router unreachable), each with what, why and the fix. A silent port is asked at every supervisor pass until its health check timeout, then every `deploy.supervise.silent_interval` (15 s), so that asking is not the traffic that keeps an idle service awake. Resource views carry `routePorts` (live: `routes.status`); `GET /v1/resources/{id}/ports`; `POST /v1/resources/{id}/ports/{kind}/{port}/test` dials the port on 127.0.0.1 and ::1 and each replica (`net.ports.test_timeout`), after a fresh look at the port's name.
- **Names behind Cloudflare.** Its proxy and tunnels carry HTTP only, so `name:port` is dead when the name's DNS record leads there. The engine looks the names of public ports up beside the route sync (`core/deploy/portnames.go`, every `net.ports.name_check`, 1 minute, 0: off) and compares the answers with Cloudflare's ranges (`net.ports.cloudflare_ranges`): all of them inside means proxied. A failed lookup keeps the last answer. The DNS service never writes a proxied record for a name a public port uses (`core/dns`), and a template's ports get names of the router's base, not the default publisher's, with a note in the plan when that name leads into a tunnel all the same.
- **Failures.** A refused dial tries the next replica; failures are written, rate-limited (`l4LogMillis`), into the service's logs; untried or failing replicas are probed every `l4ProbeMillis` (TCP connect), which writes no log line and counts in no metric. UDP sessions end on an upstream error, go when their replica goes, idle out, and are capped at `udpMaxSessions`; replies up to `udpBufferBytes`.
- **Variables.** `KILD_TCP_PROXY_DOMAIN`/`_PORT`/`_APPLICATION_PORT` and the `KILD_UDP_*` set: the host is `ui.forms.domains.tcp_host`, else for a `.localhost` base the host of `server.public_url` (when it names this server to others) or `localhost`; IPv6 literals in brackets.

## Egress (`e/*`)

Policy lives in the core; components provide paths out.

- **Core policy**: default-deny to metadata addresses, private ranges, link-local and the host's own addresses. Optional allow-lists per project by domain (through Kild's resolver) and by address range. Per-project counters and bandwidth limits.
- **Contract**: an egress component receives a project network and returns attachments. An `l3` attachment is a next hop (a device or tunnel and a routing table). An `l7` attachment is a proxy endpoint plus the proxy environment variables to inject. Components declare which they support, plus `stable_ip`, `private_dest`, `exit_node`, `ipv6`.
- **Mechanism**: traffic leaving an environment is marked; a routing rule sends marked traffic to the component's table. This works for every backend whose interfaces end in the host namespace, which is all of them except Kubernetes. In a cluster nobody would enforce it, so Kild refuses to deploy a service there while its project limits or redirects outgoing traffic (D365).

| Component | What it does | Phase |
|---|---|---|
| `e/direct` | Masquerade through the host, with the core policy | P1 |
| `e/gateway` | WireGuard tunnel to a small VPS the user owns, which gives a stable source address | P3 |
| `e/ts` | Routes to tailnet destinations through the host's own Tailscale, and to the internet through the exit node the host uses (D109) | P3 |
| `e/cf` | Cloudflare Mesh private routes. Not built: by Cloudflare's documentation its client cannot join a Mesh without taking over the host's DNS (D369) | none |

A project can combine components by destination, for example `e/ts` for private ranges and `e/gateway` for everything else.

## SSH gateway and web terminal

An SSH server embedded in the agent. The setup wizard asks for its port (D19): 2222, which never collides with the host's own SSH, or 22 on a second IP address when the server has one. The "copy command" button always includes the right port.

```
ssh <resource>.<environment>.<project>@ssh.<instance> -p 2222
```

- **Login**: public keys registered per user or workspace, or short-lived certificates issued by `kild login`. The dashboard has a "copy command" button.
- **Authorisation** is checked on every channel against the user's permission on that resource, using the key the server actually verified.
- **Shell and commands** go through the backend's `Exec`. Inside a microVM that is the guest agent over vsock.
- **Port forwarding** is dialled from inside the workload's network and limited to the project network.
- **File copy**: SFTP served by the gateway against the workload's filesystem.
- **The end of the input** (D422): a connection that breaks looks like the end of a file, so the gateway asks the client whether it is still there (`sshgw.input_check`). If it is not, a command that misses some of its input is ended, and an open upload counts as broken. On a shared connection (`ControlMaster`) OpenSSH tells only after the next message that a command was killed, so the gateway sends one every `sshgw.keepalive`.
- **Images without a shell**: an ephemeral debug container that joins the target's namespaces.
- **Audit**: every session is logged; terminal recording is optional.
- Agent forwarding is disabled.

The **web terminal** is the same `Exec` stream over an authenticated WebSocket into xterm.js, with control sequences that touch the clipboard or links filtered. At the end of a session Kild also hangs up its shell inside the container (`core/terminal/hangup.go`), because Docker, Podman and Kubernetes let it run on.

**Which shell** (D116): interactive sessions (web terminal, `kild shell`, `ssh` without a command) run the image's own shell: the login shell in `/etc/passwd` of the user the container runs as, else `$SHELL`, else `terminal.shells` (bash, ash, sh), each probed before it is used and cached per container for `terminal.shell_cache`. `terminal.shell` (and `sandbox.shell` for sandboxes) overrides it. `ssh host cmd` always runs `/bin/sh -c cmd`.

**Sandboxes** (D118): `ssh <sandbox-id>@<host> -p 2222` reaches a sandbox (shell, exec, SFTP, `-L`) with the same login and the editor role on its environment. The sandbox's header and context menu have "Connect via SSH" with the command to copy and a `~/.ssh/config` entry.

## Known hazards

- **MTU**: tunnels stack overhead. The default is 1420 with MSS clamping, auto-detected where possible.
- **Docker on the same host** sets the iptables `FORWARD` policy to `DROP`, and an accept in Kild's own nftables chain cannot override another base chain's drop. The fix is a few accept rules in Docker's `DOCKER-USER` chain, for Kild's bridges (`kild-b+`) and for what comes from other nodes (`kild-m+`, D353), re-applied after Docker restarts. The installer offers to add them (asks first; `--yes` adds them), and the doctor and every node's checks look for them, with the command.
- **ufw and firewalld**: detected by the setup wizard, with the exact rules to add shown.
- **Stale DNS**: short TTLs and removal on drain.

## As built in P1 (OXU-634)

| Piece | Where | Notes |
|---|---|---|
| `net/bridge` | `plugins/network/bridge` | One bridge per environment network (`<prefix>b<n>`), a named namespace per workload (`<prefix>w<n>`, path `/run/netns/…`) joined by a veth (`<prefix>v<n>`), driven through `ip` and `nft`. The MAC of a card and of a bridge follows from its IPv4 address (`mac`), so an address that is given again is reached at once. State in `bridge.json`; at start everything with the prefix that the state does not know is removed. Ranges already routed on the host (Docker's, VPNs, the LAN) are skipped when a /24 is allocated |
| Resolver | same | One UDP+TCP listener per gateway (aardvark-dns style). `<alias>.internal` from the network's attachments, shuffled, TTL `dnsTtlSeconds`; other names forwarded to `dnsUpstreams` or the host's resolv.conf, SERVFAIL when none answers. `/etc/netns/<ns>/resolv.conf` points at the gateway, so `ip netns exec` and runtimes that honour it need nothing else |
| Firewall | same, `nft.go` | One `inet <prefix>bridge` table, re-rendered and loaded in one `nft -f` transaction on every change. Filter chains at priority `firewallPriority` (−10). Workload → host: DNS, ICMP, replies and `hostPorts` only. Workload → workload: same bridge, or a sibling listed in `reachable_from`. Refusals are `reject` (admin-prohibited), so clients fail at once |
| `e/direct` | `plugins/egress/direct` | A library until egress has a contract (P3): masquerade, plus the deny list (RFC 1918, RFC 6598, link-local and every cloud metadata address with Azure's host service 168.63.129.16, special-purpose ranges, the host's own prefixes) with `egressAllow` exceptions |
| Limits (D47) | `nft.go` | `limit rate over N bytes/second` per workload each way (policing: excess is dropped), `blocked` keeps only DNS. Shaping with `tc tbf`/`htb` would be gentler on TCP, but the WSL2 kernel has neither `sch_tbf` nor `act_police`; switch when the target hosts are known to have them. Quotas: the core diffs `Attachment.rx_bytes`/`tx_bytes` per period and answers with Attach(limits) — throttle lowers the rate, block sets `blocked` |
| Traffic counters (D42) | `traffic.go` | Dynamic nft sets with a counter per element: `flowsN` (src . dst), `txN`, `rxN`. Inside a bridge this needs `net.bridge.bridge-nf-call-iptables=1` (br_netfilter); without it `traffic_counters` is reported false. `WatchTraffic` adds cumulative `a_to_b_bytes`/`b_to_a_bytes` to the rates |
| `n/caddy` | `plugins/ingress/caddy` | Caddy embedded; every snapshot becomes one JSON config (`caddy.Load`, graceful). Internal suffixes (`.localhost` …) get certificates from Caddy's local CA (root at `<storage>/pki/authorities/local/root.crt`, never installed into the trust store unless `installTrust`), other hosts from ACME (`acmeCA`, Let's Encrypt by default; tested against Pebble in-process). Hosts under `plainHttpSuffixes` (default `.localhost`) are also served over plain HTTP with no redirect, and the local CA's root downloads at `GET /v1/ingress/local-ca.crt` (D125). Plays `n/regular`: it binds 80/443 itself. TCP and UDP ports are userspace splice listeners on both stacks (`0.0.0.0` and `[::]`), with per-port status, failover, PROXY protocol v2 and UDP session limits (D98). Access logs come from a Caddy log-writer module, mapped to the fixed schema with the deployment and replica of the endpoint that answered |
| Custom-domain check | `core/certs` | CNAME to the generated domain, or ALIAS/ANAME/A records with the same addresses. The router reports it per host (`HostStatus`); `GET /v1/domains/check` runs the same check for the settings UI |

Known gaps: hosts that run Docker Engine with `FORWARD` policy `DROP` drop Kild's routed egress in iptables' own chain — an accept in Kild's nftables chain does not override another base chain's drop, so the doctor must check it and the fix is one rule in `DOCKER-USER` (`iptables -I DOCKER-USER -i <prefix>b+ -j ACCEPT` and the reverse with `-o`). IPv6 egress needs `net.ipv6.conf.all.forwarding=1`, which Kild does not turn on by itself (it changes how the host accepts router advertisements). No SRV records and no `<environment>.<service>.internal` names yet (the spec carries ids, not names). Wildcard certificates (DNS-01) and on-demand TLS are refused with an explanation.

## As built in P3 (net agent)

### Exposures: Cloudflare Tunnel and Tailscale (D88)

A service publishes a name through an exposure with a domain `{"kind":"tunnel","exposure":"<instance id>","host":"app.example.com"}` (Networking › Through a tunnel). It leads to that one service, so a copy of the environment, or one for a pull request, leaves it with the original, like a custom domain. The deploy engine gives the router that host as a TLS-off route carrying `exposure`, and sends the exposure a copy; the exposure forwards to the router's URL keeping `Host`, so rules, pages, maintenance and access logs work as on any route. No port opens on the host. `GET /v1/ingress/exposures` lists every exposure with the host suffixes it can publish and the state of each route (Certificates and pages › Tunnels).

| Piece | Where | Notes |
|---|---|---|
| `n/cf` | `plugins/ingress/cf` | A zone-scoped API token. The zone lookup gives the account; Kild creates a remotely managed tunnel (`config_src: cloudflare`), and each apply replaces its ingress list (`PUT …/cfd_tunnel/<id>/configurations`) ending in the `http_status:404` catch-all. One proxied CNAME per host to `<tunnel>.cfargotunnel.com`, its comment "managed by Kild (n/cf <instance>)"; a record without that comment is never changed or deleted. The apex and names more than one level below the zone are refused (free certificates cover one level) unless `allowDeepNames`. `connector: process` runs `cloudflared tunnel run` with `TUNNEL_TOKEN` in its environment (never on the command line) and restarts it after `restartSeconds`; `external` leaves it to the admin. Failed applies retry every `retrySeconds`. |
| `n/ts` | `plugins/ingress/ts` | The host's own tailscaled through the `tailscale` CLI (D109), no node of Kild's own. Hosts are `<label>.<tailnet>` (the tailnet's MagicDNS name, read from tailscaled; `tailnetDomain` overrides). The machine's own name: `tailscale serve --bg --https=443 <routerUrl>`, or `tailscale funnel` with `funnel` (public, admin-only setting). Other names: Tailscale Services, `tailscale serve --service=svc:<label>` (tagged machine; Service defined and approved in the admin console; no Funnel). tailscaled terminates TLS with the tailnet's certificate and keeps `Host`. Kild records the handlers it made in `serve.json`, never replaces one it didn't make, and reconciles every `retrySeconds`. Needs Kild's user to be the operator (`sudo tailscale set --operator=kild`). |
| Shared base | `plugins/ingress/internal/base` | The ingress contract plumbing every non-Caddy component shares: stale-generation refusal, invalid routes dropped and reported (D78), routes persisted and restored after a restart, status watch, access-log stream. |
| Host Tailscale | `core/tailscale` | The CLI client `n/ts`, `e/ts`, the doctor and the setup wizard share (`cliPath`, `socket`, `commandTimeoutSeconds`), with a fix for each usual failure: not installed, tailscaled down, not logged in, not the operator, socket refused, HTTPS certificates off, Funnel not allowed, untagged Service host. `core/tailscale/tailscaletest` is a fake CLI for tests. |

Test fakes stand in for the Cloudflare API and edge (`plugins/ingress/cf/cf_test.go`) and for the host's tailscaled (the fake CLI, `plugins/ingress/ts/ts_test.go` and the parity item `exposures.tailscale`): both prove a service answers through the exposure while nothing listens publicly.

### Egress policy, paths and accounting (D89)

Settings (workspace, project and environment scope; Egress page `/p/<project>/egress` and `PUT /v1/projects/{id}/egress`):

| Key | Default | Meaning |
|---|---|---|
| `egress.mode` | `open` | `allowlist`: only listed destinations, plus DNS and the project's own services. |
| `egress.allow` | `[]` | DNS names (`api.stripe.com`, `*.github.com`) and CIDR ranges. |
| `egress.instance` | empty | Egress component instance the project leaves through; empty = this host (`e/direct`). |
| `egress.check.url`, `egress.check.timeout` | `https://api.ipify.org`, 10 s | What "Check address" asks, from inside the environment's network. |
| `egress.accounting.interval`, `egress.accounting.retention` | 1 min, 90 days | How often bytes out are read, and how long hourly rows are kept. |
| `egress.path.cache`, `egress.call.timeout` | 1 min, 15 s | How long a path from the egress component is reused, and how long a call to it may take. |

A service sets its own mode with `egressMode` and adds entries with `egressAllow` (see [20-service-settings.md](20-service-settings.md#egress)); the core deny list (metadata, private, link-local, host addresses) applies whatever the mode.

- **Enforcement** (`net/bridge`): the policy rides on `AttachRequest.egress`. Allowed ranges go into per-workload nft sets; allowed names are learned from the bridge's own resolver answers, and only those addresses open (Cilium's `toFQDNs` approach), so a workload that bypasses the resolver gets nothing. An `l3` path is a WireGuard device (`<prefix>g<n>`) with its own routing table, fwmark rule and an unreachable default for the family it does not carry; an `l7` path is a DNAT of outbound TCP to the component's proxy port. While a path is down traffic fails rather than leaking out through the host.
- **Functions on `f/wasm`** (D336, D341) have no network of their own, so `net/bridge` does not see their policy: the runner gets the whole policy with the function and checks every request itself, by name and by address, with the same core deny list. An `l3` path reaches it through `network.v1 SetHostPaths`: the bridge brings up the same WireGuard device for a process of the host (capability `host_paths`), one holder per function, and the runner binds its sockets to it. Such a device goes with its last user, workload or holder. A function that has no path when the project gets one is let out nowhere until its device is up. An `l7` path is refused for functions. A changed policy reaches the runner within `functions.reconcile.interval`. `f/deno` and `f/workerd` cannot do this, so they refuse a project with an egress gateway.
- **Accounting**: `egtx`/`egrx` nft counters per workload address, read every `egress.accounting.interval` into hourly `egress_usage` rows (migration 00010, SQLite, Postgres and MySQL). `GET /v1/projects/{id}/egress/usage?window=24h` sums them per service and per hour. Requests of `f/wasm` functions are not counted here: they leave from the host, not from a workload address.
- **Check address**: `POST /v1/projects/{id}/egress/check` runs an HTTP request inside the environment's network namespace (`network.v1 Probe`) and compares the address the check URL saw with the path's public address.

| Component | Where | Notes |
|---|---|---|
| `e/gateway` | `plugins/egress/gateway` | WireGuard to a VPS the user owns. Kild makes the client key and preshared key and keeps them in its state; `GET /v1/egress/instances/{id}/setup` (admins; Egress page › ⋯ › Set up the gateway) gives the script to run as root on the VPS (wg-quick with the private key in a file, nft masquerade) and the public key it prints goes into `peerPublicKey`. |
| `e/ts` | `plugins/egress/ts` | An `l7` proxy per project on `portBase`+n reads the original destination (`SO_ORIGINAL_DST`) and dials it from the host, so it takes the host's Tailscale routes (D109): tailnet destinations directly; internet destinations only through `exitNode`, and only while the host itself uses that exit node and it is online (else refused: fail closed; Ensure says `sudo tailscale set --exit-node=<it> --exit-node-allow-lan-access=true`). Kild changes the host's exit node only with `manageExitNode` on (off by default), because it carries all of the host's traffic; it then runs that command itself and never clears it. Every project shares the host's tailnet identity. Only redirected connections from private sources are accepted. |
| `e/fake` | `plugins/egress/fake` | Conformance and tests: `l3` or `l7`, a fixed public address. |

Not built yet: combining components by destination (one instance per project for now).

With more than one machine, each node has its own tunnel to the gateway, with its own key and address, because WireGuard sends answers to whichever machine used a key last. The server's own machine keeps the first key and `tunnelAddress`; nodes get the next free addresses of the gateway's tunnel network. The first time a project needs the gateway on a node, Kild makes that node's key and refuses the path until the admin has run the setup script on the VPS again and added the line it prints to "Nodes on the gateway" (`nodeKeys`). Until then, sandboxes placed automatically stay on the server. After removing a node, take its line out and run the script again: until then that machine can still use the gateway. `e/ts` works only on the server's own machine and refuses other nodes.

### Template routers: nginx, Traefik, Envoy (D97)

`n/nginx`, `n/traefik` and `n/envoy` serve the same routes and rules as `n/caddy`, rendered from Go templates (`plugins/ingress/internal/tmpl`). The templates are embedded and copied into `templateDir` when that folder is empty, so an admin can edit them; each apply renders into a staging folder, validates (`nginx -t`, `envoy --mode validate`), moves the files into `configDir` and reloads (`nginx -s reload`; Traefik's file provider and Envoy's watched directory pick the change up; a change to `traefik.yml` or `envoy.yaml` restarts the process). With `manage: true` Kild runs and supervises the binary.

Rules and maintenance go through a small decision service in the component (`responder`), which evaluates them with the same code as the core's "Try a request": nginx `auth_request` (and `error_page` → `/render` for block, redirect and respond), Traefik ForwardAuth, Envoy `ext_authz`. Certificates: provided ones are written as files, `autoTls: acme` gets them with certmagic over HTTP-01 (the challenge is served by the decision service behind port 80), and internal suffixes and wildcards get a self-signed one.

| | nginx | Traefik | Envoy |
|---|---|---|---|
| Rule actions | block, redirect, respond, rewrite, headers (no response-header remove), cache, route | block, redirect, respond, request headers | block, redirect, respond, headers (no response remove; one header name is request or response), cache, route |
| Rule fields | path, host, method, query, header, cookie, ip, user_agent | same | same |

`country` is not offered (no GeoIP in these routers); custom pages stay with `n/caddy`. Template data: `.Servers` (per host and TLS, with `.Locations` longest prefix first), `.Routes` (`.Upstreams`, `.Targets`, auth, request and response headers), the ports, folders and the decision service address; see `plugins/ingress/internal/tmpl/model.go`.

## As built in P4

### The network between nodes (D353)

It starts by itself when a second machine has joined, and it goes when the last one leaves. A server alone has no interface, port, rule or range of it: its network component goes on picking its own ranges, and `core/mesh` sends it nothing.

| Piece | Where | Notes |
|---|---|---|
| The server's side | `core/mesh` | Who has which range, who may talk to whom, which way, and which names answer where. Every round (`mesh.check.interval`) it asks each machine how its paths are and sends it the whole wanted state when that changed (`SetMesh`, with a generation, as `SetConnect` does). Records only: one for the installation, one per environment and node |
| Ranges | `core/mesh/ranges.go`, `client.go` | A `/24` per environment and node out of `network.ipv4_pool`, unique in the whole installation. The highest free one is for the machines themselves: the server is `.1`, a node gets the next free number, at most 253. A range a network has already stays unless another holder comes first, or this machine or the server is in a network with it; else the environment gets another with its next deployment, and both work until its last old container is gone. Where there is a choice, the range in the way of the fewest machines is given. The machines' own range stays once a node takes part; a node that is in a network which has it steps out and says so, and `renumber` gives the machines another. The empty network of a deleted environment is removed every `mesh.cleanup.interval`, which frees its range |
| IPv6 | same | A random `/48` per installation (RFC 4193), a `/64` per environment and node, given only with `network.ipv6` on. IPv6 ranges are routed only to machines where IPv6 can be forwarded, which Kild does not turn on by itself |
| The interface | `plugins/network/bridge/mesh.go`, `dataplane_mesh_linux.go` | `<prefix>m0`, kernel WireGuard. The key is made on the machine and never leaves it. A peer that stays is never touched by a change, so nothing breaks while another is added. A taken UDP port gives the next free one, reported |
| Paths | `core/mesh/plan.go` | A machine tries the other's addresses in turn (its own, the one the server sees) for `mesh.endpoint.try` each while it hears nothing; once heard, the kernel follows it wherever it moves. Dead after `mesh.handshake.dead_after` of silence: a handshake, any bytes or the answer to a ping count as life. When either end does not hear the other, **both** send through the server's machine, and both go back when the direct path works again. The peer stays in the kernel all along, so the direct path goes on being tried |
| Without UDP | `core/nodes/link/packets.go`, `core/nodes/https.go`, `plugins/network/bridge/mesh_carrier.go` | When UDP does not get through between the server and a node, their packets go over one more connection of that node, made over TCP or HTTP like its first one (D427). To WireGuard it is one more address of the peer, on loopback. Used after `mesh.carry.after` of silence, or when full packets get lost; the peer's own addresses are tried again after `mesh.carry.retry`, then less and less often. Two nodes without UDP to the server reach each other through it, like any relayed pair. `core/mesh` shows the state `carried`, with the way |
| Packet size | `nft.go` | 1420 at most, less where the network below is narrower; TCP segments are clamped to the route in both directions |
| Names | `dns.go`, `SetRemoteNames` | Each resolver answers with its own workloads and with the replicas on other machines, given as a full snapshot with a generation. A node hears of an environment only while something of it runs there, or was about to start within `mesh.refresh.interval`. It drops those of a machine it has not heard for `mesh.handshake.dead_after`, by its own measurement, so names stay right while the server is down. Time to live `mesh.names.ttl` |
| Registry | `core/registry/nodes.go`, `core/agent/registry.go` | A second listener on the server's address in this network, for pulls only. Each node has its own login, worked out from its certificate. The agent writes it to containerd's `hosts.toml` for that one host. While packets are carried like that, the file names a port on the node's loopback, and pulls take a connection of their own (D428) |
| Pages and API | `core/api/ops_mesh.go`, `web/src/nodes/Mesh.tsx`, `kild nodes mesh` | `GET /v1/nodes/mesh`, `POST /v1/nodes/mesh/test`, `PUT /v1/nodes/mesh/relay`, `POST /v1/network/renumber`; live as `mesh.changed` on the nodes topic. Instance admins only |

Networks named after an environment span machines. The private networks of sandboxes (`sbx-<environment>`) do not: only the server's router reaches those on a node.

**What each half does without the other.** The server is down: every machine keeps its peers, rules and names, and drops names of machines it no longer hears; paths through the server are down. A machine's network component restarts: the kernel goes on, and the component reads its own state back. The server restarts: it asks first and tells second. Which paths were direct is saved, so a restart changes none, and a machine that is away then is not judged. A change of a path that reached only one end is taken back, because WireGuard drops what comes from a peer that is not in charge of that range. A machine that hangs is waited for once (`mesh.answer.timeout`) and then served on the side, so the others go on hearing what is new. A node that leaves while its agent is stopped takes its interface down with the agent's next start.

While the server's process restarts, paths over a node's own connection pause for some seconds, because it moves their packets. Paths over UDP do not.

**The rules and the interface belong together.** The rules are loaded before the interface comes up and go after it. When something on the machine removes them (restarting `nftables` flushes everybody's), the component loads them again within `mesh.check.interval`; when they do not load, it takes the interface down and says so.

#### Who is not trusted, and what stops them

A node belongs to this installation and is still not trusted by the others: whoever is root on it can change every rule there, lie to the server and send any packet. What such a node must not get is anything of an environment it does not run. It does see what it runs, and the server's machine sees relayed traffic after decryption: a path is encrypted between two machines, not from container to container.

| The hostile node tries to | What stops it | Pinned by |
|---|---|---|
| Send packets as another node, as the router, or as a container elsewhere | The receiver's WireGuard takes from a peer only sources in the ranges the core gave to it | `TestSpoofedSourceRefused`, `TestHostileNode` |
| Send from an environment it runs into one it does not | The receiver's own rules: into a bridge only from ranges of the same environment, to that bridge's ranges; checked by address, with no shortcut for established connections; counted (`refused`) | `TestCrossEnvironmentDropped`, `TestEnvironmentsStayApart` |
| Do the same through the relay | The server's machine forwards only between two ranges of one environment | `TestCrossEnvironmentDropped`, `TestMeshRelayRules` |
| Stay in an environment after its last workload there is gone, by not letting go of it | The server's list of what runs where decides, not the node's answer: ranges, routes and names go from it and from everybody else | `TestHostileNode` |
| Receive traffic of another environment by claiming its range or address | Ranges come from the core alone. A reported range counts only if nobody has it, and the server and older holders come first. An attachment's address outside the node's own range is ignored by the router | `TestHostileNode`, `TestRangeCollisionPlan` |
| Pass for another node by its public key | Whoever had a key first keeps it. A second machine with it gets no peer and is shown as a copy. Keys count in one spelling only, since base64 has several | `TestHostileNode`, `TestParseMeshOutputs` |
| Answer to names it has no part in | Names come from what the core attached there, not from what the node reports, and only for environments the core placed there. Other nodes get names and ranges only of environments they run themselves | `TestHostileNode`, `TestNamesFollowWork` |
| Make others send packets to a chosen place (cloud metadata, loopback, a LAN) | Endpoints are cut to 8; loopback, link-local, metadata, multicast and pool addresses are thrown away. What is sent there is a WireGuard handshake, never its content | `TestHostileNode` |
| Block everybody with invented networks or generations | A machine's networks decide only what is given on that machine; for the others they count when there is a choice. A generation that is out of reach is not followed | `TestHostileNode` |
| Keep everybody busy, or a path from changing, with a new key, port or address every time | These count at most once per `mesh.refresh.interval`; whether two others were told the same way looks at ranges alone | `TestHostileNode` |
| Hold every change up by not answering | It is waited for once, then served on the side | `TestHangingNodeHoldsNobodyUp` |
| Pull images it has no workload for, or push | Its login is checked at every request, with what this server placed on it right now. No writes, no lists | `TestRemovedNodeRegistry` |
| Open a private sandbox port or a dev box's editor that nobody opened through it | A node with a public router gets those routes without the access token; the server asks for it itself on what the node passes on (D371) | `TestNodeGetsNoAccessToken`, `TestFrontGuardsPrivatePorts` |
| Get into a service through the server, at a port that is not open on it | On the port for nodes, a connection that begins with a PROXY header is passed on only for the TCP ports that node's own table has, found by its address in the tunnel; it never gets the registry. What it may not have any more is cut, and it can have only so many at once | `TestRelayRefusesOthers`, `TestRelayOnePortTwoServices`, `TestRelayTellsNodesApart`, `TestSplitProxied`, `TestRelayLimit` |
| Go on after it was removed | Its peer goes from every other machine at once, its login is refused at the next request | `TestRemovedNodeRegistry`, `TestMeshOffForOneNode` |
| Reach the machines themselves | From the tunnel only pings and, on the server, the registry's port are open. Not the API, not SSH, not the LAN behind it. The other way round, a machine's address in the tunnel answers nobody on its LAN | `TestCrossEnvironmentDropped`, `TestMeshRules` |
| Reach programs on the server's own loopback through the packets it has carried | They go to WireGuard's port there and nowhere else, and only the server says which port that is on each side | `TestCarrierReachesOnlyWireGuard` |
| Have another machine's packets sent to a place of its choice by way of a carrier | A carrier is taken only on a machine's own loopback, and comes from the core | `TestCarrierMustBeLocal`, `TestCarrierIsNoAddress` |
| Put words or commands on an admin's screen | Its texts are cleaned and cut (D350); every fix and command comes from the server's own list | `TestHostileNode`, D350's tests |

Who carries the connection of a node on HTTP (Cloudflare, a proxy) is not part of the installation at all: it sees two layers of encryption, WireGuard's and TLS, and can cut the connection. Its threats are in [36-p4b-build.md](36-p4b-build.md), `nodehttps`.

Not stopped: a node with a public router ends its visitors' TLS, so it sees what they send, access tokens included. A node can drop or delay what passes through it, say that a path is dead (then it is relayed) or alive (then the other end decides), and fill its own link.

#### Known gaps

- `kild connect` learns the ranges of an environment when a session starts. If a service gets its first replica on another node after that, connect again to reach it. What a node sees as the sender is the server's address, not the person's.
- The traffic lines on the canvas count what passes a machine's own bridges, so a connection between two machines shows on each end as traffic with an address, not with a service.
- An environment that may be reached from others (`reachable_from`) works across machines in the network component, and nothing in the core turns it on yet.
- A sandbox started on a node before that node had a range of its own keeps its address, also when it is paused and resumed. Until it is created again (a dev box: rebuilt) its ports cannot be opened from outside, and say so.
- Whether a path is dead is looked at when somebody asks and when routes are synced (`deploy.routes.resync_interval`), and a machine counts as gone after `mesh.handshake.dead_after` of silence (180 s). For that long an exposed port on a node that just vanished answers 502 before it answers the page that says why (D371).
- After something flushed the firewall of a machine, its rules are missing for up to `mesh.check.interval`: the other nodes, which are of the same installation, can reach its containers until then. On a machine without a network between nodes nothing looks, as before.
- A container started on a node in the seconds between joining and the first round gets an address nobody else knows, like one from before; a new sandbox (a dev box: a rebuild) gets another, a pause and resume does not.
- An environment that got another range closes its `kild connect` sessions; open them again. With `network.ipv6` on, containers from before and after a `renumber` talk over IPv4 until all were deployed again.
- Without UDP all packets between a node and the server share one TCP connection, whichever way the node uses: what is lost there holds up what comes after it, and what talks a lot is slower. While one direct address is tried, packets to that machine wait for 0.2 to 1 s.
- The address a proxy names for a node is never tried by WireGuard. The packets of a cloud machine that does not know its own public address stay on its connection until an admin names it (`kild nodes set <node> --address`) or the server's side can be reached. A machine that drops pings stays there too.
- Two machines that are both behind a home router find no direct way to each other (no hole punching). They talk through the server.
- Tailscale on a host with `--accept-routes`, and a route that covers `network.ipv4_pool`, wins over Kild's routes there. Cilium uses UDP 51871 too: then the next free port is taken.

### Services on several nodes (D356)

With one machine none of this exists: no router table is changed, no record and no query is added.

| Piece | Where | Notes |
|---|---|---|
| Who runs what | `core/placement`, `core/deploy/place*.go` | `placement.Decide` chooses a machine per replica. A row in `placements` says which; no row means the server. The network component and the names follow by themselves: the engine attaches a replica on the machine it runs on, and D353 does the rest |
| Endpoints on other machines | `router.Span` | Only when a replica or a router is on another machine, the routers get a failover: give up on a connection after `placement.failover.dial_timeout`, treat one whose bytes nobody acknowledges as dead after `placement.failover.unacked_timeout` (`TCP_USER_TIMEOUT`, which is about the machine and not about a slow answer), leave that replica out for `placement.failover.down`, and look for another for `placement.failover.try`. A request that was sent already is repeated only when that is safe: not a `POST` |
| A silent machine | `core/deploy/lb.go` | Its replicas leave every table as soon as the server counts it as unreachable, long before anything is started elsewhere. When it is back, its copies without a row are stopped first, and only then its replicas become endpoints again. The name of the service goes to the replicas that are ready. When there is none, those on a silent machine keep it: other machines may still reach them, and each resolver leaves out the machines that it does not reach itself (`mesh.handshake.dead_after`) |
| Routers on nodes | `core/deploy/place_routes.go`, `core/router/nodes.go`, `core/api/ops_routers.go` | A node with **Accept public traffic** runs `n/caddy` under its agent. It gets the table of the server's default router, changed only where the machine makes a difference (below). A table is sent only when it differs from the last one; a node that was away gets the newest one first thing |
| Certificates | same, `ExportCertificates` | The server alone asks a certificate authority. Its router hands out the certificates of the names in a node's table, again every `placement.routers.certificates_every` and at once for a new name. A challenge that arrives at a node is passed on to the server. TLS-ALPN-01 is off while several machines answer for a name, because the authority may reach any of them |
| Addresses | `core/dns/machines.go` | A name Kild keeps with a `dns/*` provider has the server's address and that of every node whose router has the newest table, with `placement.dns.ttl`. A silent node's goes after `placement.dns.remove_after`, a draining one's at once. The server's own always stays, and if all others were silent for as long, those that answered last keep theirs. Right after a start of the server no record changes until the nodes had time to connect |

**A node's table** differs from the server's in this:

- Replicas on the same machine get `placement.routers.prefer_local` times more requests. The others stay in the pool and take over within the same request.
- What only the server can reach (functions, sandbox ports, a sleeping service, whose first request has to wake it) goes to the server's address in the network between nodes, on the registry's port, with a header that names the route. The server answers that door only for the addresses of nodes with a router, and checks a private sandbox port itself (D371).
- Credentials of DNS providers and of exposures (`n/cf`, `n/ts`) are taken out, and so are the routes only an exposure serves.
- A public TCP port whose service only the server can reach (asleep, or in a cluster) goes to that same door, with a PROXY protocol header that says who the visitor is and which port they came to (D439, `core/deploy/relay.go`). UDP and a key-value store's public address stay on the server only.

**Two routers are two routers.** Sticky sessions and canary weights come out the same on each, because both are worked out from the request and the table. Rate limits, cached responses and hit counts are kept per router: with two public nodes a limit of 100 a minute can let through 200.

**The server is off.** Nodes keep their last table and certificates, also through a restart, and go on serving everything that does not run on the server. What stops: deployments, waking up, functions, replacing a lost replica, renewing certificates, and changes of DNS records, so the server's own address stays in them. Browsers try the next address by themselves; other clients may not.

**The first public node changes records.** A custom domain that was a CNAME to the server's name becomes a pair of A and AAAA records, as a CNAME cannot name two machines that come and go. Both kinds cannot exist together, so for a moment there is neither.

#### A hostile node with a public router

Whoever is root on a node that accepts public traffic has its router, and with it:

- **the private keys of the certificates of every name it serves**, usually those of all public services. They can read and change what visitors of those names send, sessions and passwords included, on that machine and, with the keys, anywhere they can redirect traffic to, until the certificate ends or is revoked;
- as long as DNS names that machine, **new certificates of their own** for these names, because it answers the authority's challenge;
- what is in the table: upstream addresses, basic-auth hashes, the signing keys of sign-in pages and the maintenance bypass secrets. With a signing key they can let themselves through a page that asks visitors to sign in.

They do not get: keys of names the node does not serve (a wildcard certificate, or one for several names, covers more than the name it was sent for), credentials of DNS providers or tunnels, tokens of private sandbox ports, Kild's API, or the network of an environment that is neither run nor served there. Access log lines a node sends count only for routes and deployments it was given.

Keys travel over the authenticated tunnel only (D350) and are never logged. On the node they are in one file next to the table, `0600` in a directory of root's (`<agent.state.dir>/components/agent-<name>/routes.json`). They are deleted with the next table that does not have them, when the node stops accepting public traffic, when it is removed, and by `kild agent leave`. A node that was removed while it was away deletes them when it connects and is told so; one that never connects again keeps them. **After removing a node you no longer trust:** take its address out of DNS records you keep by hand, renew the certificates of those names, and change sign-in and bypass secrets.

So a node is trusted with traffic by a person, with a switch that says this, and never by itself.

#### Known gaps

- The names of services on a node resolve on every machine, but a public UDP port has no failover: datagrams to a dead replica are lost until it leaves the table.
- If every name of a router has an uploaded certificate and there is also a route without TLS, plain HTTP to those names answers 404 instead of redirecting to HTTPS.
- An update or restart of a node's agent restarts its router: connections there end, and visitors use another address or try again.
- The outbound address shown and checked for a project is that of the server. Traffic of a replica on a node leaves from the node's own address, unless the project uses an outbound gateway.
