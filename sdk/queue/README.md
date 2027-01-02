# Kild queue clients

Zero-dependency clients for the Kild queue data API (D207, D252) in Go, TypeScript and Python. Each one can publish (single and batch), pull, ack, nack, extend a lease, read stats, and run a `consume` loop that long-polls, runs your handler with bounded concurrency, extends leases, acks on success and nacks on failure.

| Language | Install | Needs |
|---|---|---|
| Go | `go get github.com/oxums/kild/sdk/queue@master` | `net/http` |
| TypeScript | `npm install @kild/queue` | `fetch` (Node 18+, Bun, Deno, Workers) |
| Python | `pip install kild-queue` | `urllib`, Python 3.9+ |

## Environment variables

When the canvas connects a service to a queue named `orders`, Kild sets `ORDERS_QUEUE_URL` and `ORDERS_QUEUE_TOKEN` on that service. `fromEnv("orders")` reads them, with the same rule Connect uses (D272, pinned by `sdk/envnames.json`): every run of characters other than ASCII letters and digits becomes one `_`, the rest is upper-cased, a trailing `_QUEUE` is dropped (so `orders_queue` and `jobs-queue` give `ORDERS_QUEUE_URL` and `JOBS_QUEUE_URL`), and a prefix that starts with a digit or with `KILD` gets `Q_` in front (`3d-renders` gives `Q_3D_RENDERS_QUEUE_URL`). With no name, or the name `queue`, it reads `QUEUE_URL` and `QUEUE_TOKEN`. `QUEUE_TOKEN` may publish and consume; `QUEUE_PUBLISH_TOKEN` may only publish.

A missing variable raises an error that names it. Fix: connect the service to the queue on the canvas, then redeploy so the variable is injected. On Workers, pass your bindings as the `env` argument of the TypeScript `fromEnv`.

## Examples

Go:

```go
q, err := queue.FromEnv("orders")
if err != nil { log.Fatal(err) }
_, err = q.Publish(ctx, map[string]any{"order": 42}, queue.PublishOptions{Group: "customer-7"})
err = q.Consume(ctx, func(ctx context.Context, m *queue.Message) error {
	var o struct{ Order int }
	if err := m.JSON(&o); err != nil { return err }
	return process(ctx, o.Order)
}, queue.ConsumeOptions{Concurrency: 4})
```

TypeScript:

```ts
import { Queue } from "@kild/queue";
const q = Queue.fromEnv("orders");
await q.publish({ order: 42 }, { group: "customer-7" });
const ac = new AbortController();
await q.consume(async (m, { signal }) => { await process(m.json(), signal); }, { concurrency: 4, signal: ac.signal });
```

Python:

```python
from kild_queue import Queue
q = Queue.from_env("orders")
q.publish({"order": 42}, group="customer-7")
stop = threading.Event()
q.consume(lambda m: process(m.json()), concurrency=4, stop=stop)
```

Bodies: a string is sent as `text/plain`, bytes as `application/octet-stream`, anything else as JSON (`application/json`). Pass a content type to override. A pulled message has `data` bytes plus `text()` and `json()` helpers; for `application/json` messages the bytes are the JSON text.

## Options and defaults

| Option | Default | Where |
|---|---|---|
| request timeout (all calls except pull) | 30 s | `WithRequestTimeout`, `requestTimeoutMs`, `request_timeout` |
| pull grace (HTTP timeout = wait + grace) | 10 s | `WithPullGrace`, `pullGraceMs`, `pull_grace` |
| consume concurrency | 1 | `Concurrency` / `concurrency` |
| consume max per pull (capped by free slots, 100) | 10 | `Max` / `max` |
| consume wait (long poll) | 20 s | `Wait` / `waitMs` / `wait_ms` |
| consume visibility (lease, always sent) | 30 s | `Visibility` / `visibilityMs` / `visibility_ms` |
| lease extension interval | visibility / 2 | `ExtendInterval` / `extendIntervalMs` / `extend_interval_ms` |
| backoff base and cap (503, network errors) | 500 ms, 30 s | `BackoffBase`, `BackoffMax` and the like |
| poll interval when long polling is off | 1 s | `PollInterval` and the like |
| nack error text length | 1000 | `MaxErrorLength` and the like |

## Delivery semantics

At least once. A pulled message is invisible for its visibility; if it is not acked in time it is delivered again with `attempts + 1` and a new receipt, and the old receipt becomes stale. After `maxAttempts` it moves to the dead letters. Handlers must be idempotent. Messages with the same `group` are delivered one at a time in publish order. A `dedupId` seen within the queue's dedup window (5 minutes by default) is not stored again (`duplicate: true`, same id). Batch publish is all or nothing.

`consume`:

- Acks when the handler returns; nacks with the error text when it throws, raises, panics or returns an error.
- Extends the lease every half visibility while the handler runs. If the extension answers 409 the lease is lost: the handler's context or signal is cancelled (Python: `message.lost` is set), and the message is neither acked nor nacked because someone else owns it now.
- On 429 it waits the `Retry-After` the server sent. On 5xx and network errors it backs off exponentially with jitter (500 ms doubling, capped at 30 s) and resets after a good pull.
- Any other 4xx (a rejected token, a wrong URL) ends the loop with that error, since retrying cannot help.
- Stops cleanly when the context or signal ends: in-flight handlers finish and are acked or nacked, then it returns. A long poll in flight is aborted (Go, TypeScript); a message delivered by an aborted poll simply becomes visible again. Python cannot cancel `urllib`, so a stop takes effect within `wait_ms`.

## Errors

Every non-2xx answer is a typed error with `status`, `code`, `title`, `detail` (what, why, how to fix) and `retryAfter` (Go `RetryAfter` duration, TypeScript milliseconds, Python seconds): `*queue.Error`, `QueueError`, `QueueError`. A request that never got an answer (DNS, refused, timeout) is a plain wrapped error in Go, `QueueNetworkError` in TypeScript and Python.

- `ack` never raises for a stale receipt: the 409 answer is turned into per-receipt results `acked`, `gone` (already acked or purged, counts as success) and `stale` (redelivered to someone else, do not treat as done).
- `nack` and `extend` raise on 409 (`stale_receipt`, lapsed lease). Check with `queue.IsStale(err)`, `err.stale`.
- 401 `token_missing`, `token_invalid`, `token_revoked`, `token_unknown_resource`: the token is wrong or was rotated; redeploy to pick up the new one. 403 `token_other_resource`, `token_verb`: the token belongs to another queue, or `QUEUE_PUBLISH_TOKEN` was used to consume. 413: over the request limit (1 MiB by default). 507: queue full. 429 `rate_limited`: slow down (500 requests/s per token by default).

Single `publish` calls are not retried by the clients: a retry after a lost answer could store the message twice. Set a `dedupId` and retry yourself when you need that.
