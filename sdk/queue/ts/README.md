# @kild/queue

Client for [Kild](https://github.com/oxums/kild) queues: publish, pull, ack and a consume loop. No dependencies. Node 18 or newer, Bun, Deno and Workers.

```sh
npm install @kild/queue
```

Connect your service to the queue on the canvas and deploy. Kild then sets `ORDERS_QUEUE_URL` and `ORDERS_QUEUE_TOKEN` for a queue named `orders`.

```ts
import { Queue } from "@kild/queue";

const q = Queue.fromEnv("orders");
await q.publish({ order: 42 }, { group: "customer-7" });

const stop = new AbortController();
await q.consume(async (m) => { console.log(m.json()); }, { concurrency: 4, signal: stop.signal });
```

A message can arrive twice, so write handlers that may run again. On Workers, pass your bindings: `Queue.fromEnv("orders", {}, env)`.

[Options, delivery and every error](https://github.com/oxums/kild/tree/master/sdk/queue#readme)
