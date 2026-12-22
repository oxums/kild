// A Kild function. fetch answers HTTP (Triggers → HTTP shows its URL),
// scheduled runs on its schedules, queue gets batches from its queues.
// Variables you set on the function arrive in env.
type Env = Record<string, string>;
type Context = { waitUntil(work: Promise<unknown>): void };
type ScheduledEvent = { cron: string; scheduledTime: number; noRetry(): void };
type Message = { id: string; body: unknown; attempts: number; ack(): void; retry(): void };
type Batch = { queue: string; messages: Message[] };

export default {
  async fetch(request: Request, env: Env, ctx: Context): Promise<Response> {
    const url = new URL(request.url);
    const name = url.searchParams.get("name") ?? "world";
    console.log(`Hello ${name} from ${url.pathname}`);
    return Response.json({ message: `Hello, ${name}!` });
  },

  async scheduled(event: ScheduledEvent, env: Env, ctx: Context) {
    console.log(`Scheduled run (${event.cron})`);
  },

  async queue(batch: Batch, env: Env, ctx: Context) {
    for (const message of batch.messages) {
      console.log(`${batch.queue} ${message.id}: ${JSON.stringify(message.body)}`);
      message.ack(); // message.retry() delivers it again later
    }
  },
};
