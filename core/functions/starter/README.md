# {{name}}

A Kild function. `{{entry}}` is its code; this README is just for you (it is never bundled or run).

## How requests arrive

Every trigger reaches the function as a call to one of the handlers its entry file exports<!-- process --> (in Python, functions of the same names)<!-- /process -->:

```ts
export default {
  fetch(request, env, ctx) {},      // HTTP
  scheduled(event, env, ctx) {},    // a schedule fired
  queue(batch, env, ctx) {},        // a batch of queue messages
};
```

- **HTTP**: `fetch` gets a standard `Request` and returns a `Response`. Call it at `/fn/<function id>/<path>` when it is public (Triggers & limits → HTTP → Public), at `/v1/functions/<function id>/invoke/<path>` with an API token otherwise, or on its own domains (Settings → Networking).
- **Schedules**: add a cron expression in Triggers & limits → Schedules (`*/5 * * * *` is every five minutes). `scheduled` gets `event.cron` and `event.scheduledTime`.
- **Queues**: consume a queue in Triggers & limits → Queues. `queue` gets `batch.messages`; call `message.ack()` when done or `message.retry()` to get it again later. Throwing retries the whole batch.

Triggers and limits also live in `.kild/function.json` when you edit in VS Code.

## Variables and secrets

Set them in the function's **Variables** tab. They arrive in `env` by name (`env.API_KEY`) and are never part of the code. A change takes effect at the next deploy.

## Logs and tracing

<!-- isolate -->
Nothing to install or import. Every invocation is traced: the request, each outgoing `fetch()`, schedules and queue batches become spans in the **Traces** tab, and every `console.log` line is linked to its trace in **Logs**.

Add your own with the global `kild`:

```ts
const user = await kild.trace("load user", { id }, () => loadUser(id)); // a span around any work
kild.log.info("Charged the card", { amount, currency });                // a structured log line
kild.metric("cart.items", items.length);                                // a value in the metrics store
return Response.json({ error: "Not found", traceId: kild.traceId }, { status: 404 });
```

`kild.log` has `debug`, `info`, `warn` and `error`. Attributes are searchable and show next to the line. `kild.span(name)` starts a span you end yourself. The types are in `.kild/kild.d.ts`, so your editor completes them.

Turn tracing, log tags or metrics off, or keep only a share of traces, in Settings (`functions.telemetry.*`) or for this function in Triggers & limits → Telemetry.
<!-- /isolate -->
<!-- process -->
Everything the function prints is in the **Logs** tab, and every invocation is a trace in the **Traces** tab. Kild gives the function the standard `OTEL_*` variables (endpoint, token, service name), so any OpenTelemetry SDK you add reports to Kild with no configuration, and continues the trace of each invocation from its `traceparent` header.
<!-- /process -->
<!-- isolate -->

## WebSockets

`fetch` can accept a WebSocket: return `Deno.upgradeWebSocket(req).response` on f/deno, or `new Response(null, { status: 101, webSocket: client })` from a `new WebSocketPair()` on f/workerd. Clients connect to the same addresses as HTTP with `wss://`; the Test tab's WebSocket mode connects and shows a live transcript. Limits: `functions.websocket.*`.
<!-- /isolate -->

## Testing

- **Test** tab: send an HTTP request, fire a schedule or deliver a queue batch, and see the response, logs and timing. Copy as curl repeats it from a terminal.
- **Invocations** tab: every call with its status, duration, logs and trace. Replay one in Test.
- **VS Code** (the VS Code button): edit with your editor's full language support, and Test runs your unsaved working copy, not the deployed code.

## Deploying

Deploy (⌘S) checks the code, bundles it and switches every trigger to the new version once it runs. Each deploy is a revision: roll back from the function's history.

## Limits

- Timeout, memory and concurrency: Triggers & limits → Limits and permissions (defaults: `functions.invoke.timeout`, the runner's own).
- Code size: `functions.files.max_bytes` for all files together; put large assets in a bucket.
- Request and response bodies: `functions.http.max_body`.
- Outgoing network: the project's egress rules and the function's `permissions.net`.

## Learn more

- Functions: https://github.com/lu2000luk/kild/blob/master/docs/10-functions-sandboxes-ai.md
- Tracing and logs in functions: https://github.com/lu2000luk/kild/blob/master/site/src/content/docs/guides/function-tracing.mdx
<!-- isolate -->
- WebSockets in functions: https://github.com/lu2000luk/kild/blob/master/site/src/content/docs/guides/function-websockets.mdx
<!-- /isolate -->
