# KV and queue connection strings: plan

**Status: built 2026-12-22.** Milestone **P3c** ([15-roadmap.md](15-roadmap.md)), decisions D314 to D323 in [01-decisions.md](01-decisions.md). User guide: `site/src/content/docs/guides/connection-strings.mdx`. Where the build departs from this plan, the decisions say why:

- A public store has its own allowed addresses instead of the service's access policy (D317), and the queue has no `sqs.<base>` name (D319).
- The `kv-` prefix is not reserved: only a real clash is refused, at staging (D320). Private queue name: `kild-queue.internal`, and `queue.internal` while no service has it.
- The number in a queue URL belongs to the queue, not the project (D319).
- FIFO is a switch of its own (D322). `MGET` is one moment only up to a size (D318).
- Edge case 18's clients are covered by recorded requests, not by a client matrix in CI. Edge case 16: a KV store or queue has no backup of its own, so only a restore of the whole instance applies, and it brings the keys back with the resources.

## What it is

A KV store (`kv/*`) and a queue (`q/*`) get an optional **connection string**: a compatibility adapter in front of the Kild resource, so an app keeps using the client library it already knows.

- **KV speaks Redis (RESP2 and RESP3).** `redis://default:<key>@kv-sessions.internal:6379` works with redis-py, ioredis, node-redis, go-redis, Jedis and Lettuce, for caches, sessions and rate limiters.
- **Queues speak SQS.** An SQS-compatible HTTP endpoint, the way buckets already speak S3 through `core/s3gw` ([24-p2-storage.md](24-p2-storage.md)). Any AWS SDK, Celery's SQS transport, Laravel's `sqs` driver, Shoryuken and similar tools work with an endpoint URL and a key pair.

It is an adapter, not a second store. Values and messages live in the resource's own store (`kv/builtin`, `kv/redis`, `q/builtin`, `q/redis`), and the dashboard, the data API and the adapter all see the same data. Turning the connection string off stops the adapter and touches no data.

## Owner answers (2026-12-21)

| Question | Answer |
|---|---|
| Queue protocol | The SQS API. Queues already work like SQS (pull, ack, nack, visibility timeout, dead letters), so it maps nearly 1:1 |
| How much Redis | Strings and TTL. GET/SET with options, MGET/MSET, DEL, EXISTS, the INCR family, EXPIRE/TTL/PERSIST, SCAN/KEYS, connection commands, and keyspace notifications through SUBSCRIBE. Anything else is refused with a message naming the command |
| Where it is reachable | Always on the environment's private network; reachable from outside only through an opt-in toggle, over TLS, behind the service's access policy |
| Where in the roadmap | Before P4, as P3c |

## Prior art (research to repeat and deepen at build time)

- **Redis serialization protocol:** RESP2 and RESP3, `HELLO`, and how clients negotiate the protocol version. https://redis.io/docs/latest/develop/reference/protocol-spec/
- **Redis command semantics to copy exactly:** `SET` options, the `TTL` return values (-1 and -2), `SCAN` cursor rules, and the keyspace notification channel names. https://redis.io/docs/latest/commands/ and https://redis.io/docs/latest/develop/use/keyspace-notifications/
- **Redis-protocol servers that are not Redis, and how they report unsupported commands:**
  - Upstash Redis (a serverless subset with an HTTP mode): https://upstash.com/docs/redis/overall/rediscompatibility
  - Cloudflare's Redis-compatible offering, Garnet (Microsoft), DragonflyDB, KeyDB and Kvrocks (Redis on RocksDB, Apache).
  - Kvrocks' list of supported commands is the closest model for "a real store behind a RESP front".
- **Go RESP servers to read or reuse:**
  - `tidwall/redcon` (a small, fast RESP server library, MIT).
  - `alicebob/miniredis` (already a test dependency): its command table and error strings.
- **SQS:**
  - The AWS query and JSON protocols (`AWSJsonProtocol_1.0`, `X-Amz-Target: AmazonSQS.<Action>`; the SDKs moved to JSON in 2023). https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-making-api-requests-json.html
  - SigV4, already verified by the S3 gateway.
  - The API reference: https://docs.aws.amazon.com/AWSSimpleQueueService/latest/APIReference/
- **SQS-compatible servers:**
  - ElasticMQ (Scala; the reference for edge cases).
  - LocalStack's SQS provider.
  - goaws (Go).
  - Their test suites list what clients actually call.
- **Clients to test against at build time:** boto3, AWS SDK for JavaScript v3, aws-sdk-go-v2, Celery (kombu SQS transport), Laravel's SQS queue driver; redis-py, ioredis, node-redis, go-redis, Jedis; and the `connect-redis` and `rate-limiter-flexible` npm packages as real caller patterns.

## Design

### Turning it on

- **Per-resource setting:** a KV or queue resource's Settings tab gets a **Connection string** section with two toggles:
  - **On**, which defaults to off: the resource config `compat.enabled`, staged like other resource config.
  - **Reachable from outside**, which defaults to off: `compat.public`.
- **Instance and project switches:** `kv.compat.enabled` and `queue.compat.enabled` (both default `true`) let an admin forbid it for a whole instance or project. With the switch off, the toggle is disabled and explains which setting to change.
- **Variables on, wires drawn:** turning it on adds the variables below to the resource, and drawing an edge to a service injects them as usual, so `${{ Sessions.REDIS_URL }}` works and draws a wire.

### KV: the Redis front

- **Where it listens:**
  - A RESP listener per node on the environment network, at `kv-<name>.internal:6379`. One listener serves every KV resource of the environment; the hostname and the key in `AUTH` pick the resource. This uses the same internal DNS the bridge already serves.
  - With `compat.public`, the router adds a TLS TCP route (`rediss://`, SNI-routed on the shared TLS port, D98-style) behind the service's access policy (D199): allowed addresses and machine tokens apply. A browser sign-in is impossible for a Redis client, so a protected KV is reachable from outside only by a key or an allowed address. The toggle says so.
- **Auth:**
  - **Key format:** a key per resource, like S3 keys. `AUTH <key>` or `AUTH default <key>` (Redis 6 ACL form); the key is 40 characters and sealed at rest with the project's data key.
  - **Permissions:** `read` or `readwrite`.
  - **Rotation:** rotate keeps the old key until it is revoked.
  - **Before AUTH:** an unauthenticated connection gets `-NOAUTH Authentication required.` for every command except `AUTH`, `HELLO` (with `AUTH`), `PING` and `QUIT`.
- **Commands:**
  - **Connection:** `PING`, `ECHO`, `QUIT`, `RESET`, `AUTH`, `HELLO 2|3`, `SELECT 0` (any other db: an error naming the setting), `CLIENT SETNAME/GETNAME/ID/INFO/SETINFO`, `COMMAND` (with `COUNT`/`DOCS` returning the real supported list, so clients that probe can adapt), and `INFO` (server, clients, keyspace sections only, with the store's counts).
  - **Strings:**
    - `GET`, `SET` (`EX`/`PX`/`EXAT`/`PXAT`/`NX`/`XX`/`KEEPTTL`/`GET`), `SETNX`, `SETEX`, `PSETEX`, `GETSET`, `GETDEL`, `GETEX`, `MGET`, `MSET`, `MSETNX`, `STRLEN`, `APPEND`.
    - `APPEND` and `GETSET` need atomic read-modify-write: the KV contract gains a compare-and-set `Put` (`if_version`).
  - **Counters:** `INCR`, `INCRBY`, `DECR`, `DECRBY`, `INCRBYFLOAT` (on `Incr`).
  - **Keys:** `DEL`, `UNLINK`, `EXISTS`, `EXPIRE`, `PEXPIRE`, `EXPIREAT`, `PEXPIREAT` (with `NX`/`XX`/`GT`/`LT`), `TTL`, `PTTL`, `EXPIRETIME`, `PERSIST`, `TYPE` (always `string` or `none`), `SCAN` (`MATCH`, `COUNT`, `TYPE string`; the cursor is the store's list token), `KEYS` (capped at `kv.compat.keys_max`, after which it errors and points to `SCAN`), `DBSIZE`, `RANDOMKEY` (if the store can, else an error), `RENAME`/`RENAMENX` (as a CAS sequence), and `FLUSHDB` (only with `kv.compat.allow_flush`, off by default; it maps to `Clear`).
  - **Pub/sub:**
    - `SUBSCRIBE` and `PSUBSCRIBE` on `__keyspace@0__:<key>` and `__keyevent@0__:<event>` channels, fed by `Watch`. Events: set, del, expired, expire, incrby.
    - `CONFIG SET notify-keyspace-events` is accepted and recorded per connection, so libraries that set it don't fail.
    - Plain pub/sub on other channels is refused: KV is not a message bus, and the error points to queues.
  - **Pipelining** works, since RESP is request/response in order. **`MULTI`/`EXEC`/`WATCH`/`DISCARD`** are refused in P3c: the error says transactions are not supported and names a single-command alternative (`SET NX`, `INCR`). A later phase may add them over the contract's `Bulk` if callers need it.
  - **Everything else** (lists, hashes, sets, sorted sets, streams, Lua, modules, `CLUSTER`, `MONITOR`, `DEBUG`) gets `-ERR unknown command '<name>'`, which is the error clients expect. A **Commands** view in the Settings section lists what is supported, and the access log names each refused command with a count, so an admin sees what an app tried.
- **Limits, all settings:** `kv.compat.max_clients` per resource, `kv.compat.max_value_bytes` (defaults to the store's limit), `kv.compat.max_pipeline`, `kv.compat.idle_timeout`, `kv.compat.keys_max`, and the data API rate per key (`dataapi.rate`) so the adapter cannot bypass the data API's back-pressure. Over the rate: `-BUSY` isn't standard, so the adapter delays the reply up to `kv.compat.max_delay`, then answers `-ERR rate limited, retry after N ms (setting dataapi.rate)`.

### Queues: the SQS front

- **Where it answers:**
  - On the environment network at `http://queue.internal` (`AWS_ENDPOINT_URL_SQS`).
  - With `compat.public`, on the instance address at `/sqs/` or on `sqs.<base>` when wildcard DNS exists, over HTTPS.
  - Both protocols are served: the JSON one (`application/x-amz-json-1.0`, `X-Amz-Target`) and the older query one (form POST, `Action=`), because older SDKs and Celery's kombu send the query protocol.
- **Auth:**
  - **Request signing:** SigV4, reusing the S3 gateway's verifier, with service name `sqs`.
  - **Keys:** an access key id `KILD` plus 16 characters and a secret per queue resource, exactly like bucket keys. A key is scoped to one queue, so `ListQueues` returns just that queue.
  - **Region:** any value is accepted and echoed.
- **Queue URL:** `<endpoint>/<project-slug>/<queue-name>`. `GetQueueUrl` maps the name to it, and the account id slot is a fixed per-project number.
- **Actions mapped onto the queue contract:**

| SQS action | Kild |
|---|---|
| `SendMessage`, `SendMessageBatch` (10 max, 256 KiB total) | `Publish` (batch); `DelaySeconds` → delay; `MessageGroupId` → ordering key; `MessageDeduplicationId` → deduplication id; message attributes stored with the message (the contract gains an attributes map) |
| `ReceiveMessage` (`MaxNumberOfMessages` 1 to 10, `WaitTimeSeconds` 0 to 20, `VisibilityTimeout`, `AttributeNames`, `MessageAttributeNames`, `ReceiveRequestAttemptId`) | `Pull` with wait and visibility; `ApproximateReceiveCount` = attempts; `SentTimestamp`, `ApproximateFirstReceiveTimestamp` from the row |
| `DeleteMessage`, `DeleteMessageBatch` | `Ack` by receipt handle |
| `ChangeMessageVisibility`, `ChangeMessageVisibilityBatch` | `Extend`; a timeout of 0 → `Nack` with no delay |
| `GetQueueUrl`, `ListQueues`, `GetQueueAttributes` | Queue stats: `ApproximateNumberOfMessages`, `...NotVisible`, `...Delayed`, `VisibilityTimeout`, `RedrivePolicy` (the dead-letter settings), `FifoQueue` (true if ordering is on) |
| `PurgeQueue` | `Purge`, only with `queue.compat.allow_purge` (off by default); otherwise `AccessDenied` with the setting named |
| `CreateQueue`, `DeleteQueue`, `SetQueueAttributes`, `TagQueue` | `CreateQueue` for an existing name returns its URL (idempotent, as clients call it on start). Everything else is refused with `UnsupportedOperation`: queues are made and changed on the canvas, and the message says where |

- **FIFO names:** a queue whose ordering key is on accepts the `.fifo` suffix in its name as an alias, because FIFO clients insist on it.
- **Errors:** SQS JSON or XML error bodies with standard codes (`AWS.SimpleQueueService.NonExistentQueue`, `InvalidParameterValue`, `ReceiptHandleIsInvalid`, `OverLimit`, `RequestThrottled`), with Kild's what/why/fix in the message.

### Variables injected

| KV | Queue |
|---|---|
| `REDIS_URL` (`redis://default:<key>@kv-<name>.internal:6379/0`), `REDIS_HOST`, `REDIS_PORT`, `REDIS_PASSWORD` (sealed); with public on, `REDIS_PUBLIC_URL` (`rediss://...`) | `SQS_QUEUE_URL`, `AWS_ENDPOINT_URL_SQS`, `AWS_REGION`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` (sealed); with public on, `SQS_PUBLIC_QUEUE_URL` |

A service already wired to a bucket gets `AWS_ACCESS_KEY_ID` from it too. When both are present, the queue's AWS variables are named `SQS_ACCESS_KEY_ID` and `SQS_SECRET_ACCESS_KEY`, and the panel shows the client snippet that passes them explicitly. Which one wins is shown on the edge, not guessed.

### Web

- **Connection string section:**
  - The toggles.
  - The string itself, masked with a copy button; copying asks for no confirmation, but revealing is logged.
  - A key table (make, rotate, revoke with confirmation, last used, permission).
  - The supported-commands list (KV) or the supported-actions list (queue).
  - Snippets for Node, Python, Go and the CLI (`redis-cli -u`, `aws sqs receive-message --endpoint-url`).
- **Context menu entries:** on the KV and queue cards, **Copy connection string** and **Turn on connection string**.
- **Metrics:** the Metrics tab gains compat traffic (commands or actions per second, refused commands), split from data API traffic.

### Accounting and logs

Each adapter request is a data API request for metrics, rate limits and the access log (`gate=redis` or `gate=sqs`), with the command or action, the key id, bytes and the result.

## Edge cases (pin each with a test at build time)

1. **Name clash with a real Redis:** the environment also runs a Redis service. The internal name `kv-<name>` never collides with a service name, because the prefix is reserved and service names can't start with it.
2. **RESP version:** a client sends `HELLO 3` before `AUTH`. With the `AUTH` arguments it authenticates in one step; without them it gets the NOAUTH error in RESP3 form.
3. **Binary values:** binary-safe keys and values (null bytes, invalid UTF-8) round-trip unchanged. The KV contract already uses bytes, so this is checked end to end, dashboard included (shown as hex).
4. **TTL precision:** the KV stores have different resolutions (builtin milliseconds, redis milliseconds). `TTL` rounds as Redis does, and `PEXPIRE 1` followed by `GET` returns nil.
5. **SCAN under writes:** a key that exists for the whole scan is returned at least once, and a cursor from a deleted or restored resource gets an error, not wrong data.
6. **Big values and pipelines:** a value over the limit gets an error naming `kv.compat.max_value_bytes`, and the connection stays usable. A 10,000-command pipeline is answered in order, without buffering more than `kv.compat.max_pipeline` replies.
7. **Slow subscriber:** keyspace events queue up to a bound; past it the connection is closed with an error naming the setting, as Redis does with `client-output-buffer-limit pubsub`.
8. **Key rotation and revocation:** rotating keeps open connections. Revoking closes those authenticated with that key within a second, and their next command gets an error, not a hang.
9. **Toggle off:** turning the connection string off while clients are connected closes them with a clear error, removes the variables in the same staged change, and the deploy diff shows it.
10. **The store goes down** (`kv/redis` or `q/redis` unreachable): commands get `-ERR` or SQS `ServiceUnavailable` saying the store is unreachable and naming the component page; the listener stays up.
11. **SQS long polls:** a `ReceiveMessage` with `WaitTimeSeconds=20` behind a proxy or Cloudflare (100 s limit) works. With public on, the wait is capped at `queue.compat.max_wait`, and a client that disconnects mid-wait leaks no waiter (`queue.pull.max_waiters` holds).
12. **Visibility edge cases:** `ChangeMessageVisibility` on a receipt that has expired gets `ReceiptHandleIsInvalid`; `DeleteMessage` with an old receipt after redelivery succeeds silently, as SQS does.
13. **FIFO:** a `.fifo` name on a queue without ordering is refused with the setting to turn on; a missing `MessageGroupId` on an ordered queue is refused as SQS does.
14. **Clock skew:** a SigV4 request more than 15 minutes off gets `RequestTimeTooSkewed`, with the server time in the message.
15. **Previews:** a PR environment gets its own keys and an empty store; the parent's connection string never works there.
16. **Backups and restores:** restoring keeps the keys (so apps keep working), and a restore into another environment makes new ones.
17. **Ports in use:** port 6379 already taken on the environment network by a deployed service is impossible, because the listener is on the reserved internal address, not the service network range. With public on, the shared TLS port is used, so no new port opens on the host.
18. **Older clients:** an SDK that sends the query protocol with XML responses, and Celery's kombu using `ListQueues` with a prefix, are both covered by the client matrix in CI.

## Open questions for build time

- Should `MULTI`/`EXEC` come in a later phase over `Bulk`? Decide from the refused-command counts in the access log after launch.
- Should SQS's `CreateQueue` for a new name be allowed to create a queue resource when the token has the project-level permission, for apps that create queues on start (Celery does by default)? The plan says no: the error tells the user to set `predefined_queues` in Celery or turn off auto-create.
