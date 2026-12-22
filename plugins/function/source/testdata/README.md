# Fixtures

One function per preset (`testdata/<preset>/`), all with the same behaviour, for `protocol_test.go`. "log" is standard output or error. Every HTTP call first logs `called <path>`.

| Path | Behaviour |
|---|---|
| `/echo` (and any other) | 200 `application/json`: `{"method", "path", "query" (raw, without ?), "body" (text), "trigger" (the x-kild-trigger header or null), "token" (KILD_TRIGGER_TOKEN of the environment or null), "greeting" (GREETING of the environment)}` |
| `/headers` | 201 `text/plain`, headers `x-one: 1`, two `set-cookie`: `a=1` and `b=2`, body `made` |
| `/empty` | 204, no body |
| `/throw` | fails with the message `boom` before it answers |
| `/stream` | 200 `text/plain`: `one\n`, flushed, a second of sleep, `two\n` |
| `/cut` | 200 `text/plain`: `one\n`, flushed, 100 ms of sleep, then fails with `cut here` |
| `/early` | Go, Rust, Java and .NET only: `one\n` is written but not flushed, then it fails with `too early` |
| `/slow` | a second of sleep, then 200 `done` |
| schedule | logs `scheduled <cron> <scheduledTime>`; cron `throw` fails with `boom`; cron `exit` (PHP) calls `exit`; cron `no-retry` says that a retry is no use, where the language can |
| queue | for each message logs `message <id> <attempts> of <queue>` and asks for it again when `body.retry` is true; a body with `throw: true` fails with `boom` |
