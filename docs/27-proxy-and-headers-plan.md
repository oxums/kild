# Plan: Host rewrite, client IP headers and "behind a proxy"

Status: **plan, not built**. Owner's request 2026-12-15. Decision numbers are assigned when each part is built.

The asks:

1. Per domain: rewrite the `Host` header the app receives (host spoofing).
2. Per domain: the header name(s) the app receives the client IP in (a list).
3. Instance-wide: "this instance sits behind a proxy" (when not exposed through Tailscale or a Cloudflare tunnel), with presets (Cloudflare, Fastly, …) and a custom header mapping.
4. The same "behind a proxy? which?" choice per custom domain.

## Why this matters beyond the app

Today the router takes the TCP peer as the client. Behind Cloudflare that peer is a Cloudflare edge address, so every visitor looks like a handful of Cloudflare IPs:

- **Rate limits:** login lockouts (`auth.login.max_failures`, keyed by email and IP) and router rate limits hit everyone at once.
- **Records:** audit and access logs record Cloudflare's addresses.
- **Router rules:** `remote_ip` rules match the wrong thing.

So part 3 fixes Kild itself, not only the apps behind it: the resolved client IP must flow into `core/auth` (`Meta.IP`), audit, access logs and router rules.

## 1. Host rewrite per domain

- **Domain field:** `upstreamHost` (string). Empty means the app gets the host the visitor used (today's behaviour). Validated as `host[:port]`.
- **Original host:** the visitor's host still goes in `X-Forwarded-Host`.
- **Use cases:**
  - Apps that answer only on one configured host, like Ghost's `url` or WordPress `siteurl`.
  - Upstreams that pick a virtual host, such as an S3 virtual-hosted bucket.
  - Serving a staging domain without the app knowing.
- **Routes:**
  - Hosts are grouped today by target port (D73), one HttpRoute per `(service, port)`. They become grouped by `(port, upstreamHost)`.
  - Route ids stay `<resource>:<port>` for the default group, so nothing that exists changes. Other groups get `<resource>:<port>:h<short hash>`.
- **Contract:** additive `HttpRoute.upstream_host = 19`. In Caddy this is `reverse_proxy` `header_up Host` (Caddy docs, reverse_proxy › headers).
- **Template:** `x-kild.domains[].host_header`.
- **UI:** a "Host header" field in the domain row's edit popover, empty by default with the visitor's host as placeholder. The row shows a small `→ host` badge when it is set.

## 2. Client IP header names per domain

- **Domain field:** `clientIpHeaders` (list of header names).
- **Default** comes from the new setting `router.client_ip.headers`, `X-Forwarded-For, X-Real-IP`. Caddy already sets `X-Forwarded-For/-Proto/-Host`.
- **What the router does:** it removes every listed header that came from the visitor (a visitor can send them), then sets each one to the resolved client IP. For `X-Forwarded-For` it appends, as the standard says.
- **Per domain only, not per service:** a service has several domains (its generated `app.kild.localhost`, `stuff.xyz.com`, `example.com`), and each can need different headers. The instance default fills the gap.
- **Use cases:** apps that read `CF-Connecting-IP`, `True-Client-IP`, `X-Client-IP` and similar.
- **Validation:** RFC 7230 token names. `Host`, `Content-Length`, `Connection`, `Transfer-Encoding` and `Cookie` are refused, with a message saying why.
- **Contract:** additive `HttpRoute.client_ip_headers = 20`. Routes group by this too.
- **UI:** a tag input with suggestions (`X-Forwarded-For`, `X-Real-IP`, `CF-Connecting-IP`, `True-Client-IP`, `Fastly-Client-IP`), in the same popover as part 1.

## 3. Instance behind a proxy

### Settings

| Setting | Meaning |
|---|---|
| `router.proxy.mode` | `none` (default) · a preset · `custom` |
| `router.proxy.trusted_ranges` | custom only: CIDRs the proxy connects from |
| `router.proxy.client_ip_header` | custom only: where the proxy puts the visitor's IP |
| `router.proxy.proto_header`, `router.proxy.host_header` | optional, custom only |
| `router.proxy.strict` | count `X-Forwarded-For` from the right, skipping trusted hops (MDN's rule). On by default |
| `router.proxy.ranges_refresh` | how often preset IP lists are refetched (24h) |

### Presets

Each preset is data, a table in `core/router/proxypresets.go`, not code paths:

| Preset | Trusted ranges | Client IP from |
|---|---|---|
| Cloudflare | https://www.cloudflare.com/ips-v4 and /ips-v6 | `CF-Connecting-IP` |
| Fastly | `https://api.fastly.com/public-ip-list` | `Fastly-Client-IP` |
| AWS CloudFront | `ip-ranges.json`, service CLOUDFRONT | `CloudFront-Viewer-Address` (strip the port) |
| Akamai | customer-specific ranges, entered by hand | `True-Client-IP` |
| Generic load balancer | entered by hand (private ranges suggested) | `X-Forwarded-For`, rightmost untrusted |

**Lockdown** (refuse every connection not from the proxy's ranges) is env-only: `KILD_ROUTER_PROXY_LOCKDOWN=1`, off by default, with no setting, API or UI switch. It can lock you out of the dashboard, so turning it on takes shell access to the server. When it is on, `kild doctor` and the Settings card say so and name the variable to unset. It is ignored while `router.proxy.mode` is `none`, so no list means no lockout.

### Range lists

- Fetched through the existing SSRF-guarded fetcher.
- The last good list is kept in the data directory, and each preset also ships a bundled list, so a fresh install with no internet still works.
- A failed refresh keeps the old list and raises a doctor warning that names the URL and the setting.

### Router implementation

- Caddy is embedded, so Kild registers its own `http.ip_sources.kild` module that serves the current ranges from memory. The server-level `trusted_proxies`, `client_ip_headers` and `trusted_proxies_strict` options then come from settings.
- The resolved IP lands in Caddy's `client_ip` variable, which `remote_ip` matchers, access logs and Kild's handlers already read.
- Kild's own HTTP server, the API behind the router, reads the same resolved IP, from a header the router sets and only trusts from loopback.

### Tunnels and Tailscale

- **`n/cf`:** traffic arrives over the tunnel from loopback, and cloudflared always sets `CF-Connecting-IP`. That exposure trusts it automatically, so it needs no setting.
- **`n/ts`:** the peer is the real tailnet node.
- `router.proxy.mode` applies to the `n/regular` exposure only, and the UI says so.

### Detection

- While the mode is `none`, the router counts requests whose peer is in a known preset's ranges, or that carry that preset's header.
- Past a threshold (`router.proxy.detect_min`), Settings shows "Looks like this instance is behind Cloudflare. Use the Cloudflare preset?" with one click to apply.
- Visible at `GET /v1/router/proxy/detect` and in `kild doctor`.

## 4. Per custom domain

- **Domain field:** `proxy`, one of `inherit` (default) · `none` · a preset · `custom` (the same fields as part 3).
- **Use case:** one domain behind Cloudflare while the rest hit the server directly.
- **How the router applies it:** Caddy's trusted-proxy options are per server, not per host. A per-domain override is a Kild handler at the top of that route. It re-resolves the client IP when the peer is in that domain's ranges and overwrites the `client_ip` variable before rules, rate limits and logs run.
- **Contract:** additive `HttpRoute.proxy = 21`, a `ProxyTrust` message with ranges, header, strict and secret reference. Routes group by this too.
- **UI:** a "Behind a proxy" segmented picker with preset logos in the domain row's popover. The row shows the preset's icon when it is set.

## API, CLI, docs

- **API and CLI:** every field is in the resource config schema and the token API. Settings are `kild config set router.proxy.mode cloudflare`. Detection is `GET /v1/router/proxy/detect` and `kild router proxy detect`.
- **Docs:** `docs/06-networking.md` (exposures, router contract) and `docs/20-service-settings.md` (Networking).

## Order of work

1. Part 3 without detection: settings, presets, range module, the resolved IP flowing into auth, audit, logs and rules. Biggest win, and it fixes login lockouts behind Cloudflare.
2. Parts 1 and 2: domain fields, route grouping, router, UI popover.
3. Part 4: per-domain proxy trust.
4. Detection banner and doctor check.

Each step is one agent, run after the previous one. Tests use a fake range server; nothing contacts Cloudflare, Fastly or AWS in tests.

## Owner's answers (2026-12-15)

1. No Vercel preset.
2. Lockdown exists, but only as the env variable `KILD_ROUTER_PROXY_LOCKDOWN`, off by default.
3. Client IP headers, the Host rewrite and proxy trust are all per domain (each host of a service), not per service.

## Sources

- MDN, X-Forwarded-For (rightmost trusted parsing, spoofing): https://developer.mozilla.org/docs/Web/HTTP/Headers/X-Forwarded-For
- Cloudflare HTTP request headers (CF-Connecting-IP, True-Client-IP): https://developers.cloudflare.com/fundamentals/reference/http-request-headers/
- Caddy community, `trusted_proxies` with Cloudflare, `client_ip_headers`, `trusted_proxies_strict` and combining sources: https://caddy.community/t/cloudflare-proxy-x-forwarded-for-client-ip-issue/25154, https://caddy.community/t/multiple-trusted-proxies-directives/23765
- caddy-cloudflare-ip (a dynamic IP source module, the model for `http.ip_sources.kild`): https://pkg.go.dev/github.com/malua/caddy-cloudflare-ip
- Datadog Security Labs, IP spoofing in cloud environments: https://securitylabs.datadoghq.com/articles/challenges-with-ip-spoofing-in-cloud-environments/
