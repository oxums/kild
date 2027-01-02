# Kild key-value clients

Zero-dependency clients for the Kild key-value data API (D207) in Go, TypeScript and Python. Each one can get, put (with expiry, compare-and-set and put-if-absent), delete, list by prefix (one page or an iterator over every key), read and write in bulk (atomic), increment counters, set expiry, read stats, and watch changes with automatic resume.

| Language | Install | Needs |
|---|---|---|
| Go | `go get github.com/oxums/kild/sdk/kv@master` | `net/http`, Go 1.23+ (iterators) |
| TypeScript | `npm install @kild/kv` | `fetch` (Node 18+, Bun, Deno, Workers) |
| Python | `pip install kild-kv` | `urllib`, Python 3.9+ |

## Environment variables

When the canvas connects a service to a store named `sessions`, Kild sets `SESSIONS_KV_URL` and `SESSIONS_KV_TOKEN` on that service. `fromEnv("sessions")` reads them, with the same rule Connect uses (D272, pinned by `sdk/envnames.json`, which every client and the web app test against): every run of characters other than ASCII letters and digits becomes one `_`, the rest is upper-cased, a trailing `_KV` is dropped (so `sessions_kv` and `cache.kv` give `SESSIONS_KV_URL` and `CACHE_KV_URL`), and a prefix that starts with a digit or with `KILD` gets `KV_` in front (`2fa codes` gives `KV_2FA_CODES_KV_URL`). With no name, or the name `kv`, it reads `KV_URL` and `KV_TOKEN`. `KV_TOKEN` may read and write; `KV_READ_TOKEN` may only read.

A missing variable raises an error that names it. Fix: connect the service to the store on the canvas, then redeploy so the variable is injected. On Workers, pass your bindings as the `env` argument of the TypeScript `fromEnv`.

## Examples

Go:

```go
db, err := kv.FromEnv("sessions")
if err != nil { log.Fatal(err) }
_, err = db.Put(ctx, "user/42", map[string]any{"name": "Ada"}, kv.PutOptions{TTL: time.Hour})
e, err := db.Get(ctx, "user/42") // errors.Is(err, kv.ErrNotFound) when missing or expired
_, err = db.Put(ctx, "user/42", updated, kv.PutOptions{IfVersion: e.Version})
var ke *kv.Error
if errors.As(err, &ke) && ke.Code == "version_mismatch" { /* someone else wrote it: read again; ke.CurrentVersion */ }
hits, err := db.Incr(ctx, "hits/today", 1, kv.IncrOptions{TTL: 24 * time.Hour})
for k, err := range db.Keys(ctx, kv.ListOptions{Prefix: "user/"}) { /* k.Key, k.Version */ }
for ev, err := range db.Watch(ctx, kv.WatchOptions{Prefix: "config/"}) { /* ev.Type, ev.Key */ }
tenant := db.Namespace("tenant-7") // same store, another namespace
```

TypeScript:

```ts
import { KV, KVError } from "@kild/kv";
const kv = KV.fromEnv("sessions");
await kv.put("user/42", { name: "Ada" }, { ttl: 3600 });
const e = await kv.get("user/42"); // null when missing or expired
try { await kv.put("user/42", { name: "Ada L." }, { ifVersion: e!.version }); }
catch (err) { if (err instanceof KVError && err.versionMismatch) { /* read again; err.currentVersion */ } }
const { value } = await kv.incr("hits/today", 1, { ttl: 86400 });
for await (const k of kv.keys({ prefix: "user/" })) console.log(k.key);
const ac = new AbortController();
for await (const ev of kv.watch({ prefix: "config/", signal: ac.signal })) console.log(ev.type, ev.key);
```

Python:

```python
from kild_kv import KV, KVError
kv = KV.from_env("sessions")
kv.put("user/42", {"name": "Ada"}, ttl=3600)
e = kv.get("user/42")  # None when missing or expired
try:
    kv.put("user/42", {"name": "Ada L."}, if_version=e.version)
except KVError as err:
    if err.version_mismatch: ...  # read again; err.current_version
kv.incr("hits/today", 1, ttl=86400)
for k in kv.iter_keys(prefix="user/"):
    print(k.key)
for ev in kv.watch(prefix="config/", stop=stop_event):
    print(ev.type, ev.key)
```

Values: a string is stored as `text/plain`, bytes as `application/octet-stream`, anything else as JSON (`application/json`). Pass a content type to override. A read value has the raw bytes plus `text()` and `json()` helpers, its `version` (the store's write counter at its last write, used for compare-and-set) and `expiresAt` (unix ms, 0 when it never expires; Go uses `time.Time`, zero when it never expires).

TTLs are whole seconds and are rounded up (Go takes a `time.Duration`). Leaving the TTL out uses the store's default TTL, if it has one; `keepTtl` keeps the current expiry; `expire(key, 0)` removes it.

Keys are 1 to 2048 bytes of UTF-8 (the setting `kv.key.max_bytes`). The clients percent-encode each key segment and keep `/` literal, so keys with spaces, `%`, `#`, `?` or any Unicode round-trip; empty segments (`a//b`), `.` and `..` are refused by the server.

## Options and defaults

| Option | Default | Go / TypeScript / Python |
|---|---|---|
| request timeout (each attempt) | 30 s | `WithRequestTimeout` / `requestTimeoutMs` / `request_timeout` |
| retries after 429, 503, network errors | 3 | `WithRetries` / `retries` / `retries` |
| retry backoff base and cap | 500 ms, 30 s | `WithBackoff` / `backoffBaseMs`, `backoffMaxMs` / `backoff_base`, `backoff_max` |
| watch idle before reconnecting | 45 s | `WithWatchIdle` / `watchIdleMs` / `watch_idle` |
| largest answer read (Go) | 256 MiB | `WithMaxResponse` |

## Retries

Every call is retried after a 429 (waiting the `Retry-After` the server sent) and when the request never left (connection refused, DNS). Reads, unconditional puts and deletes, and `expire` are also retried after a 503 `store_unavailable` and after a network error, since doing them twice gives the same result. `incr`, `bulk` and conditional writes (`ifVersion`, `ifAbsent`) are not: the server may have applied the first attempt even though its answer was lost, and a second increment would count twice (a second conditional write would fail with a misleading 412). Their error says what happened; check the key and retry yourself. Backoff is exponential with jitter (half to full of base times two to the attempt, capped).

TypeScript and Python can only tell that a request never left from the error code (`ECONNREFUSED`, `ENOTFOUND` and the like); an unknown network error counts as sent.

## Watch

`watch` streams `put`, `delete`, `expire`, `clear` and `resync` events for keys under a prefix (`text/event-stream`). Events carry `key`, `ns`, `version` and `expiresAt`, not values: `get` the key.

- Every event's id is its version. When the connection drops, goes silent (no byte for the idle time; the server pings every 15 s), or the server answers 429 or 5xx, the client reconnects with backoff and sends `Last-Event-ID` with the version of the last event it delivered. An event cut off mid-way was never delivered, so it comes again; nothing the store still keeps is missed. `onError` sees each reconnect and its reason.
- A watch with no `since` starts from now: the client reads the store version first and watches from it, so a reconnect before the first event misses nothing either.
- `410 too_old`: the store no longer keeps changes that far back (it keeps the last `kv.watch.buffer`). `resync` (an event, after which the watch ends): this reader fell too far behind. In both cases read `stats().version`, list every key again, then watch with `since` set to that version. A change made during the listing may then arrive twice; apply events by version.
- `501 no_watch`: the store (Redis) cannot watch.

## Errors

Every non-2xx answer is a typed error with `status`, `code`, `title`, `detail` (what, why, how to fix), `retryAfter` (Go `RetryAfter` duration, TypeScript milliseconds, Python seconds), `currentVersion` and `index`: `*kv.Error`, `KVError`, `KVError`. A request that never got an answer is a wrapped error in Go, `KVNetworkError` (with `sent`) in TypeScript and Python. Go also has `errors.Is(err, kv.ErrNotFound)`, `kv.ErrVersionMismatch` and `kv.ErrTooOld`.

| Status | Code | Meaning and fix |
|---|---|---|
| 404 | `not_found` | The key is missing or expired. `get` returns null / None (Go: `ErrNotFound`). |
| 412 | `version_mismatch` | `ifVersion` or `ifAbsent` did not hold: someone else wrote the key. `currentVersion` is its version now (0: absent); for `bulk`, `index` names the op and nothing was applied. Read again and retry. |
| 409 | `not_a_number`, `overflow` | `incr` on a value that is not a decimal integer, or past the 64-bit range. |
| 400 | `invalid` | A bad key, TTL or body; the detail names it. |
| 410 | `too_old` | `watch` from a version the store no longer keeps: list again (see Watch). |
| 413 | `value_too_large` | Over the store's value limit (1 MiB by default, `valueMaxBytes`). |
| 507 | `kv_full` | The store is full; deletes still work. |
| 501 | `no_watch` | The store cannot watch. |
| 401 | `token_missing`, `token_invalid`, `token_revoked`, `token_unknown_resource` | The token is wrong or was rotated; redeploy to pick up the new one. |
| 403 | `token_other_resource`, `token_verb` | The token belongs to another store, or `KV_READ_TOKEN` was used to write. |
| 429 | `rate_limited` | Slow down; retried after `Retry-After`. |
| 503 | `store_unavailable` | The store (for example Redis) is down; retried where safe. |
