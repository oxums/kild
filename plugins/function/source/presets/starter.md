# {{name}}

A Kild function. `{{entry}}` is its code; this README is just for you.

## Handlers

`{{entry}}` starts with all three. Keep the ones you need:

- **HTTP**: called at `/fn/<function id>/<path>` when it is public (Triggers & limits → HTTP → Public), at `/v1/functions/<function id>/invoke/<path>` with an API token otherwise, or on its own domains (Settings → Networking). On its own domains, what you write and flush reaches the client while the function still runs; the other two send the answer when it is whole.
- **Schedules**: add a cron expression in Triggers & limits → Schedules (`*/5 * * * *` is every five minutes).
- **Queues**: consume a queue in Triggers & limits → Queues. The handler returns the ids of the messages to deliver again later; a failure delivers the whole batch again.

## Packages

{{packages}} Commit the lock file too: without it a later build may get other versions.

## Variables and secrets

Set them in the function's **Variables** tab. They are environment variables and never part of the code. A change takes effect at the next deploy.

## Logs and tracing

Everything the function prints is in the **Logs** tab, and every invocation is a trace in the **Traces** tab. Kild sets the standard `OTEL_*` variables, so any OpenTelemetry SDK you add reports to Kild with no configuration.

## Deploying

Deploy (⌘S) builds a container image and switches every trigger to it once it runs. When the build fails, its log starts with the file and line. A function that is not called sleeps and starts again with the next call.

## Limits

- Timeout, memory and concurrency: Triggers & limits → Limits and permissions.
- Code size: `functions.files.max_bytes` for all files together; put large assets in a bucket.
- Images, the compiler's memory and the start limit of this language: Settings → Components → Source functions.

## Learn more

- Function languages: https://github.com/lu2000luk/kild/blob/master/site/src/content/docs/guides/function-languages.mdx
