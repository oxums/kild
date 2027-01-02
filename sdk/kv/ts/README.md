# @kild/kv

Client for [Kild](https://github.com/oxums/kild) key-value stores: get, put, compare-and-set, list, bulk, counters and watch. No dependencies. Node 18 or newer, Bun, Deno and Workers.

```sh
npm install @kild/kv
```

Connect your service to the store on the canvas and deploy. Kild then sets `SESSIONS_KV_URL` and `SESSIONS_KV_TOKEN` for a store named `sessions`.

```ts
import { KV, KVError } from "@kild/kv";

const kv = KV.fromEnv("sessions");
await kv.put("user/42", { name: "Ada" }, { ttl: 3600 });
const e = await kv.get("user/42"); // null when missing or expired
try {
  await kv.put("user/42", { name: "Ada L." }, { ifVersion: e!.version });
} catch (err) {
  if (err instanceof KVError && err.versionMismatch) { /* somebody else wrote it: read again */ }
}
await kv.incr("hits/today", 1, { ttl: 86400 });
for await (const k of kv.keys({ prefix: "user/" })) console.log(k.key);
```

On Workers, pass your bindings: `KV.fromEnv("sessions", {}, env)`.

[Options, retries, watch and every error](https://github.com/oxums/kild/tree/master/sdk/kv#readme)
