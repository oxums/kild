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
| `c/microvm`, `c/kvm` | The VM monitor starts inside the prepared namespace; traffic is redirected between the veth and the tap; the guest gets its address at boot |
| `c/kubernetes` | `foreign`: the cluster keeps its own networking. A per-environment gateway pod joins the mesh, and the cluster's DNS forwards Kild's internal domain to Kild's resolver |

## Addresses

- **IPv6**: one random unique-local `/48` per installation, subdivided by environment, node and workload.
- **IPv4**: each environment-and-node pair gets a `/24` from a configurable private pool. The pool avoids the ranges Tailscale and Docker use, is checked for collisions with the host's LAN, and can be changed.
- **Dual-stack from the start.** Railway launched IPv6-only and had to add IPv4 because many apps listen on `0.0.0.0` only.

The scheme is fixed in P1 so multi-node needs no renumbering. It should be prototyped before it is frozen.

## Isolation

- Each environment has its own bridge. Forwarding between bridges is dropped.
- Environments cannot reach each other by default, even in the same project. Projects are always isolated from each other.
- **"Reachable from other environments"** (D14) is a per-project flag, off by default. When it is on, forwarding is allowed between that project's environment networks, and a workload can reach a service in a sibling environment by the name `<environment>.<service>.internal`. Nothing changes for other projects. Environments created from fork pull requests are never included, in either direction. Turning the flag on or off is a staged change and is written to the audit log.
- Across nodes, the receiving node checks source and destination prefixes.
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
- **Exposure**: how traffic reaches a router. `n/regular` binds public ports and runs ACME. `n/cf` runs `cloudflared` pointed at the router. `n/ts` opens Tailscale listeners that forward to the router.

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
| `n/cf` (P3) | Tunnel configuration is managed remotely through the API. Generated names are flat (`svc-env.example.com`), because free Cloudflare certificates cover one subdomain level. A zone-scoped token; the apex and any name outside the configured base are refused; only records Kild created are touched; one record per hostname rather than a blanket wildcard. Raw TCP is reported as unsupported |
| `n/ts` (P3) | Embeds `tsnet`. One Tailscale node per service by default, which also works with Headscale. Tailscale Services (one node, many names) as an option. Funnel is admin-only |

### Automatic domains

A fresh install with no domain gets working URLs: wildcard-DNS names based on the public IP (sslip.io style) on public installs, or `ts.net` names on Tailscale. Shared wildcard-DNS services share certificate rate limits across all their users, so the wizard encourages adding a real domain early.

### Wake on request and zero-downtime switching

When a route has no ready endpoint, its upstream is the core's **activator**. It holds the request in a bounded queue, asks the backend to start the workload, waits for health, then forwards. This works behind any router and avoids the 502 Railway returns on a cold start.

Switching deployments: the new one passes health, is added as `active`, the old one becomes `draining` after the overlap window, and is removed at its deadline. WebSockets get an explicit drain deadline so old deployments can exit.

### Router pages: building, deploy failed, not responding, starting, maintenance, not found (D86)

While a service cannot answer, the router serves a page instead of a bare error. All of Kild's built-in pages share one design (the owner's Figma frame "Kild/Building"): the Kild sphere and a big title in Cal Sans on near-black, the explanation in muted text, and at the bottom left a countdown ("Retrying in 5s", the number in the accent colour) above the status and request id. Each page is self-contained (a 3 KB subset of the font and a 192 px WebP logo inlined, about 15 KB), so it loads with no further request. Reduced motion stops the slowly turning sphere and the springy title swap.

| Page | When | Status | Title |
|---|---|---|---|
| Building | Nothing of the service serves and a deployment is on its way: queued or waiting (Waiting), building (Building), pulling and starting (Deploying). Only when `router.pages.building` (per environment, project, workspace or instance; on by default) or the service's own `config.buildingPage` (Router tab: Project, On, Off) allows it | 503 | `{{state}}` |
| Deploy failed | Nothing serves, nothing is on its way, and the service's newest deployment failed (a failed first deploy, say). No countdown unless `router.pages.failed_retry` is set | 503, no Retry-After | Deploy failed |
| Starting | The route has no endpoint, nothing is on its way and the last deploy did not fail | 503 | Starting |
| Not responding | The app refused the connection or timed out | 502/504 | Not responding |
| Waking up | The activator gave up waiting | 503 | Waking up |
| Maintenance | Maintenance mode is on | 503 | Under maintenance |
| Not found | No route claims the host (served by the router itself, not customisable) | 404 | Not found |

- **Retrying.** Pages count down from their Retry-After and at 0 fetch themselves again: the same kind of page swaps its title and text in place (Building → Deploying without a flash) and counts down again; anything else (the app is back, or another page) replaces it with a GET. Without scripts a meta refresh reloads. `router.pages.deploying_retry` (5 s) for building, starting and waking, `router.pages.error_retry` (10 s) for not responding, the maintenance Retry-After for maintenance; `router.pages.auto_retry` turns the countdown off for every page but Building. `router.pages.accent` colours the countdown.
- **Pages are for browsers** (owner's answer 2026-12-15). A request gets a page, built-in or custom, only when it is a browser loading a page: `core/router.IsBrowser` (a `Mozilla/` User-Agent that is no bot, crawler, link preview, uptime checker, headless browser or HTTP library such as curl, wget, python-requests, Go-http-client, okhttp, axios, node-fetch or Postman, and an `Accept` naming `text/html`). The routers match the same RE2 patterns (`BrowserUA`, `NotBrowserUA`; Caddy's `header_regexp`). Every other request gets what it would get with no page: the proxy's own error (status, empty body) for not responding and waking; for maintenance, building, starting and deploy failed a plain `503` (with `Retry-After`, except deploy failed) whose body is JSON when `Accept` names JSON (`{"error":"not_ready","state":"building","retryAfter":5}`, `{"error":"maintenance",…}`, `{"error":"deploy_failed"}`) and one line of text otherwise; for not found a plain 404. `router.pages.browsers_only` off: any request whose `Accept` names `text/html` gets the page. Always `Cache-Control: no-store` (RFC 9110 §15.6.4, §10.2.3, §12.5.1), so no cache keeps a page once the app is up.
- **A failed deploy** leaves nothing on its way: the building page goes. If nothing serves and the newest deployment failed, the domains show Deploy failed (the route tables keep, for such a service still in its environment, a route without endpoints from that deployment); a later deploy brings back Building. A service whose newest deployment crashed after running is not covered: its host is no longer routed.
- **Routes for deployments on their way.** The route tables include, for each service nothing serves, its deployment furthest along the pipeline, as an HTTP route without endpoints (no TCP/UDP ports until it serves), so the router can answer for its domains and get their certificates early. Every deployment created or moved resyncs the routes (an `AfterCommit` hook on `deployment.created` and `deployment.state`).
- **Table size.** A route carries only the pages it can serve now: Not responding always; Starting when it has no endpoints (or route rules to another service), Waking while asleep, Maintenance while on, Building while a deployment is on its way, Deploy failed after a failed deploy.
- **Custom pages.** A project (Certificates and pages) or a service (Router tab) can set its own HTML for every page but Not found, `errorPages.building` and `errorPages.failed` included, with the placeholders `{{service}}`, `{{retry_after}}`, `{{state}}` (Waiting, Building, Deploying; Starting on the starting page, Deploy failed on the deploy failed page), `{{accent}}`, `{{status}}` and `{{request_id}}`. "Start from Kild's page" copies the built-in one; the preview shows it with sample values.

Sources: RFC 9110 (503 + Retry-After, Accept), [Render's free instances](https://render.com/docs/free) (an interstitial loading page for browsers while a service spins up), [Fly.io autostart](https://fly.io/docs/reference/fly-proxy-autostop-autostart/) (the proxy holds the request until the machine is healthy; Kild's activator does the same for sleeping services).

### TCP and UDP ports

Optional and only if the admin configures a port range. A port is allocated from the pool, kept sticky per service, and checked against ports already in use on the host. Implemented as destination NAT in Kild's table.

## Egress (`e/*`)

Policy lives in the core; components provide paths out.

- **Core policy**: default-deny to metadata addresses, private ranges, link-local and the host's own addresses. Optional allow-lists per project by domain (through Kild's resolver) and by address range. Per-project counters and bandwidth limits.
- **Contract**: an egress component receives a project network and returns attachments. An `l3` attachment is a next hop (a device or tunnel and a routing table). An `l7` attachment is a proxy endpoint plus the proxy environment variables to inject. Components declare which they support, plus `stable_ip`, `private_dest`, `exit_node`, `ipv6`.
- **Mechanism**: traffic leaving an environment is marked; a routing rule sends marked traffic to the component's table. This works for every backend whose interfaces end in the host namespace, which is all of them except Kubernetes. On Kubernetes the backend maps an `l3` attachment to the cluster's own mechanism, or uses `l7`.

| Component | What it does | Phase |
|---|---|---|
| `e/direct` | Masquerade through the host, with the core policy | P1 |
| `e/gateway` | WireGuard tunnel to a small VPS the user owns, which gives a stable source address | P3 |
| `e/ts` | Routes to tailnet destinations and exit nodes; one tag per project so tailnet rules can scope it | P3 |
| `e/cf` | Cloudflare Mesh private routes. It reaches private destinations; on free plans it does not give a stable public address | P4 |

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
- **Images without a shell**: an ephemeral debug container that joins the target's namespaces.
- **Audit**: every session is logged; terminal recording is optional.
- Agent forwarding is disabled.

The **web terminal** is the same `Exec` stream over an authenticated WebSocket into xterm.js, with control sequences that touch the clipboard or links filtered.

## Known hazards

- **MTU**: tunnels stack overhead. The default is 1420 with MSS clamping, auto-detected where possible.
- **Docker on the same host** sets the iptables `FORWARD` policy to `DROP`, and an accept in Kild's own nftables chain cannot override another base chain's drop. The fix is one accept rule for `kild-` bridges in Docker's `DOCKER-USER` chain, re-applied after Docker restarts. The installer offers to add it (asks first; `--yes` adds it) and the doctor checks it, with a one-click fix.
- **ufw and firewalld**: detected by the setup wizard, with the exact rules to add shown.
- **Stale DNS**: short TTLs and removal on drain.

## As built in P1 (OXU-634)

| Piece | Where | Notes |
|---|---|---|
| `net/bridge` | `plugins/network/bridge` | One bridge per environment network (`<prefix>b<n>`), a named namespace per workload (`<prefix>w<n>`, path `/run/netns/…`) joined by a veth (`<prefix>v<n>`), driven through `ip` and `nft`. State in `bridge.json`; at start everything with the prefix that the state does not know is removed. Ranges already routed on the host (Docker's, VPNs, the LAN) are skipped when a /24 is allocated |
| Resolver | same | One UDP+TCP listener per gateway (aardvark-dns style). `<alias>.internal` from the network's attachments, shuffled, TTL `dnsTtlSeconds`; other names forwarded to `dnsUpstreams` or the host's resolv.conf, SERVFAIL when none answers. `/etc/netns/<ns>/resolv.conf` points at the gateway, so `ip netns exec` and runtimes that honour it need nothing else |
| Firewall | same, `nft.go` | One `inet <prefix>bridge` table, re-rendered and loaded in one `nft -f` transaction on every change. Filter chains at priority `firewallPriority` (−10). Workload → host: DNS, ICMP, replies and `hostPorts` only. Workload → workload: same bridge, or a sibling listed in `reachable_from`. Refusals are `reject` (admin-prohibited), so clients fail at once |
| `e/direct` | `plugins/egress/direct` | A library until egress has a contract (P3): masquerade, plus the deny list (RFC 1918, RFC 6598, link-local and every cloud metadata address, special-purpose ranges, the host's own prefixes) with `egressAllow` exceptions |
| Limits (D47) | `nft.go` | `limit rate over N bytes/second` per workload each way (policing: excess is dropped), `blocked` keeps only DNS. Shaping with `tc tbf`/`htb` would be gentler on TCP, but the WSL2 kernel has neither `sch_tbf` nor `act_police`; switch when the target hosts are known to have them. Quotas: the core diffs `Attachment.rx_bytes`/`tx_bytes` per period and answers with Attach(limits) — throttle lowers the rate, block sets `blocked` |
| Traffic counters (D42) | `traffic.go` | Dynamic nft sets with a counter per element: `flowsN` (src . dst), `txN`, `rxN`. Inside a bridge this needs `net.bridge.bridge-nf-call-iptables=1` (br_netfilter); without it `traffic_counters` is reported false. `WatchTraffic` adds cumulative `a_to_b_bytes`/`b_to_a_bytes` to the rates |
| `n/caddy` | `plugins/ingress/caddy` | Caddy embedded; every snapshot becomes one JSON config (`caddy.Load`, graceful). Internal suffixes (`.localhost` …) get certificates from Caddy's local CA (root at `<storage>/pki/authorities/local/root.crt`, never installed into the trust store unless `installTrust`), other hosts from ACME (`acmeCA`, Let's Encrypt by default; tested against Pebble in-process). Plays `n/regular`: it binds 80/443 itself. TCP proxies are plain splice listeners. Access logs come from a Caddy log-writer module, mapped to the fixed schema with the deployment and replica of the endpoint that answered |
| Custom-domain check | `core/certs` | CNAME to the generated domain, or ALIAS/ANAME/A records with the same addresses. The router reports it per host (`HostStatus`); `GET /v1/domains/check` runs the same check for the settings UI |

Known gaps: hosts that run Docker Engine with `FORWARD` policy `DROP` drop Kild's routed egress in iptables' own chain — an accept in Kild's nftables chain does not override another base chain's drop, so the doctor must check it and the fix is one rule in `DOCKER-USER` (`iptables -I DOCKER-USER -i <prefix>b+ -j ACCEPT` and the reverse with `-o`). IPv6 egress needs `net.ipv6.conf.all.forwarding=1`, which Kild does not turn on by itself (it changes how the host accepts router advertisements). No SRV records and no `<environment>.<service>.internal` names yet (the spec carries ids, not names). Wildcard certificates (DNS-01) and on-demand TLS are refused with an explanation.
