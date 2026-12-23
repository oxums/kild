# What a shim of f/source does

A shim is the small server around a user's handler. All nine speak the same protocol to Kild, so a trigger never depends on the language. `protocol_test.go` is this page as a table: it drives every shim with the fixture of its language in `testdata/`.

## Start and stop

1. It listens on `0.0.0.0:$PORT` (8080) and prints `kild: <KILD_ENTRY> listening on :<port>` once it does. A handler file that cannot be loaded ends the process with a code other than 0 and the error in the log.
2. It takes `KILD_TRIGGER_TOKEN` out of the environment before any handler runs.
3. On SIGTERM (it is PID 1) it takes no new connections, lets calls in progress finish for up to 10 seconds, and exits with code 0. An idle kept-alive connection does not hold it up.

## A call

| Request | Goes to | Answer |
|---|---|---|
| `x-kild-trigger: schedule` and `x-kild-trigger-token` equal to the token (which is not empty) | the schedule handler, with the JSON body `{"cron", "scheduledTime"}` (ms since 1970) | 204, `x-kild-retry: true` (`false` when the handler said that a retry is no use, where the language has a way to) |
| the same with `queue` | the queue handler, with `{"queue", "messages": [{"id", "body", "attempts", "timestamp"}]}` | 200, `application/json`, `{"retry": ["id", ...]}`: the messages to deliver again |
| the same with another word | nothing | 400, title `Unknown trigger` |
| anything else | the HTTP handler. `x-kild-trigger` and `x-kild-trigger-token` are removed first: they are someone else's | what the handler answers |

- A trigger body that is not JSON, or is `null`, counts as `{}`. Missing fields get defaults: cron and queue `""`, scheduledTime now, attempts 1, timestamp now.
- No handler for the call: 501 with the title `No fetch handler`, `No scheduled handler` or `No queue handler` and a detail that shows the handler to write.
- The handler fails (exception, panic, error result) before its answer began: 500, title `The function threw`, detail `<type>: <message>. The stack trace is in the function's logs.` The stack goes to the log. The process keeps running.
- Kild's own answers are `application/problem+json` with `title` and `detail`.
- The handler is called exactly once per request, whatever happens to the connection.
- Any method reaches the handler. Clients that do not finish their request do not hold up the calls of others.
- An idle kept-alive connection stays open: the router closes it. A shim that did could close it just as the next call arrives. PHP answers one call per connection.

## An answer

- It is streamed: what the handler wrote and flushed reaches the client before the handler ends.
- An answer that is cut (the handler fails after it began) is **seen** as cut: the connection ends without the last chunk or before `content-length` bytes. It never ends as if it were whole. A body that does not fit the handler's own `content-length` is cut too.
- Node, Bun and Python: what cannot be sent (a status that does not exist, a line break in a header, no `Response` from `fetch`) is an error of the handler, so a 500.
- When the client leaves, the handler learns it in its language's own way, and nothing keeps the process busy.
- `HEAD` gets the headers and no body. Several `set-cookie` headers stay several. Repeated request headers and chunked request bodies arrive whole.
