# {{name}}

A Kild function, compiled to WebAssembly. `{{entry}}` is its code; this README is just for you.

## Handlers

`{{entry}}` starts with all three. Keep the ones you need:

- **HTTP**: called at `/fn/<function id>/<path>` when it is public (Triggers & limits → HTTP → Public), at `/v1/functions/<function id>/invoke/<path>` with an API token otherwise, or on its own domains (Settings → Networking).
- **Schedules**: add a cron expression in Triggers & limits → Schedules (`*/5 * * * *` is every five minutes).
- **Queues**: consume a queue in Triggers & limits → Queues. {{retry}}

## Compiling

Compile (⌘S) shows errors in the editor within seconds. Deploy (⌘⇧S) runs what was compiled. The first compile of a language on this server downloads its toolchain once.

## Packages

{{packages}}

## Variables and secrets

Set them in the function's **Variables** tab. {{variables}} A change takes effect at the next deploy.

## What WebAssembly has not

- No files and no sockets of its own: it reaches the network with HTTP requests. {{http}}
- No threads. {{limits}}
- Memory and time: Triggers & limits → Limits and permissions.

## Logs

Everything the function prints is in the **Logs** tab, and every invocation is a trace in the **Traces** tab.
