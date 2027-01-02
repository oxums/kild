// Uses each @kild package that is installed beside it, against a server that says back what it got (try-npm.sh).
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { readdirSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";

const kept = new Map();
const server = createServer(async (req, res) => {
  let body = "";
  for await (const part of req) body += part;
  const json = (o) => res.setHeader("content-type", "application/json").end(JSON.stringify(o));
  if (req.headers.authorization !== "Bearer t") return res.writeHead(401).end();
  if (req.method === "PUT") { kept.set(req.url, body); return json({ version: 7 }); }
  if (req.method === "POST") return json({ id: "m1" });
  res.setHeader("kild-version", "7").setHeader("content-type", "application/json").end(kept.get(req.url));
});
await new Promise((done) => server.listen(0, "127.0.0.1", done));
const url = `http://127.0.0.1:${server.address().port}`;

const tries = {
  async kv({ KV }) {
    const kv = KV.fromEnv("a", {}, { A_KV_URL: url, A_KV_TOKEN: "t" });
    await kv.put("user/1", { name: "Ada" });
    const e = await kv.get("user/1");
    assert.deepEqual([e.json(), e.version], [{ name: "Ada" }, 7]);
  },
  async queue({ Queue }) {
    const q = Queue.fromEnv("a", {}, { A_QUEUE_URL: url, A_QUEUE_TOKEN: "t" });
    assert.equal((await q.publish({ order: 1 })).id, "m1");
  },
  async workflows({ PATH, serve, workflow }) {
    const handler = serve([workflow("one", async () => 1)]);
    const res = await handler(new Request("http://app" + PATH, { method: "POST", body: "{}" }), {});
    assert.equal(res.headers.get("kild-workflows"), "1"); // it answers, and refuses what Kild has not signed
    assert.ok(res.status >= 400);
  },
  async "component-sdk"({ service }) {
    const { EgressService } = await import("@kild/component-sdk/gen/kild/egress/v1/egress_pb.js");
    assert.ok(service(EgressService, {}));
    writeFileSync("component.mjs", 'import { serve } from "@kild/component-sdk"; serve(() => ({}));');
    assert.match(spawnSync(process.execPath, ["component.mjs"], { encoding: "utf8" }).stderr, /started by kild/);
  },
};
const names = readdirSync("node_modules/@kild");
assert.ok(names.length);
for (const name of names) {
  await tries[name](await import(`@kild/${name}`));
  console.log(`@kild/${name}: works on Node ${process.version}`);
}
server.close();
