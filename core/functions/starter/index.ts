/// <reference path="./.kild/kild.d.ts" />
// ↑ Types for your editor only. Kild needs no import: `kild` is a global.

// A Kild function: three handlers, one per trigger. Each is optional.
//   fetch     answers HTTP (Triggers & limits → HTTP shows its URL)
//   scheduled runs on the function's schedules (cron)
//   queue     gets batches of messages from the queues it consumes
// Requests, outgoing fetch() and console.* are traced and logged for you;
// kild.trace, kild.log and kild.metric add your own. See README.md.

export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    const name = url.searchParams.get("name") ?? "world";

    // A span of its own in the trace (Traces tab), with attributes.
    const greeting = await kild.trace("build greeting", { name }, async (span) => {
      const text = `Hello, ${name}!`;
      span.setAttribute("greeting.length", text.length);
      return text;
    });

    // Structured log: the line links to this request's trace.
    kild.log.info(`Greeted ${name} on ${url.pathname}`, { name, path: url.pathname });

    // Variables and secrets you set on the function arrive in env.
    const from = env.GREETING_FROM ?? "Kild";

    return Response.json({ message: greeting, from, traceId: kild.traceId, at: new Date().toISOString() });
  },

  async scheduled(event) {
    // Plain console output is captured too, and tagged with the run's trace.
    console.log(`Scheduled run (${event.cron}) due at ${new Date(event.scheduledTime).toISOString()}`);
  },

  async queue(batch) {
    // A value in the metrics store (a gauge), e.g. to chart batch sizes.
    kild.metric("queue.batch_size", batch.messages.length, { queue: batch.queue });
    for (const message of batch.messages) {
      await kild.trace("handle message", { "message.id": message.id }, async () => {
        kild.log.info(`${batch.queue}: ${JSON.stringify(message.body)}`, { attempts: message.attempts });
        message.ack(); // message.retry() delivers it again later
      });
    }
  },
} satisfies KildHandlers;
