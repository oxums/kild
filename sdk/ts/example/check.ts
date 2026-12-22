// The TypeScript SDK's component for test/sdkcheck. What it does is written down in sdk/BEHAVIOUR.md
// ("The component the test drives"): the other SDKs have the same one.

import { writeFileSync } from "node:fs";
import { join } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";

import { ConnectError, serve, service } from "../src/index.ts";
import { BuildCacheService } from "../src/gen/kild/buildcache/v1/buildcache_pb.js";
import { EgressService } from "../src/gen/kild/egress/v1/egress_pb.js";

interface Config {
  name: string;
  port?: number;
}

if (process.env.SDK_CHECK_NOISE === "line") console.log("hello from the component");
if (process.env.SDK_CHECK_NOISE === "partial") process.stdout.write("hello");

serve<Config>((env) => {
  let cfg: Config = { name: "" };
  return {
    info: {
      id: "e/sdk-check",
      kind: "egress",
      version: "0.1.0",
      displayName: "SDK check",
      configVersion: 2,
      liveReload: true,
      contracts: { egress: [process.env.SDK_CHECK_CONTRACT || "1.0"] },
      instanceSchema: {
        type: "object",
        additionalProperties: false,
        required: ["name"],
        properties: {
          name: { type: "string", minLength: 2, maxLength: 20, default: "check" },
          port: { type: "integer", minimum: 1, maximum: 65535, default: 1 },
          mode: { type: "string", enum: ["a", "b"], default: "a" },
          tags: { type: "array", maxItems: 2, items: { type: "string" }, default: [] },
          sub: { type: "object", required: ["q"], properties: { q: { type: "string", default: "" } } },
        },
      },
    },
    configure(c) {
      env.log.debug("configuring");
      if (c.name === "reject") throw new Error("the name reject is reserved");
      cfg = c;
      env.log.info("configured", { name: c.name });
    },
    validate: (c) => (c.name === "taken" ? [{ path: "/name", message: "is taken", code: "unavailable" }] : []),
    test(c) {
      const ok = c.name !== "offline";
      const message = ok ? "reached" : "cannot reach it";
      return { ok, message, steps: [{ name: "Reach it", ok, message }] };
    },
    resolveOptions: (r) => [{ value: r.query, label: r.query }],
    migrate: () => ({ config: { name: "migrated" }, notes: ["renamed"] }),
    reconcile: (desired) => [`saw ${desired === undefined ? 0 : JSON.stringify(desired).length} bytes`],
    health() {
      if (cfg.port === 13) throw new Error("port 13 is unlucky");
    },
    close() {
      env.log.info("closing");
      writeFileSync(join(env.stateDir, "closed"), "");
      if (process.env.SDK_CHECK_CLOSE === "hang") return new Promise<void>(() => {});
    },
    services: [
      service(EgressService, {
        async ensure({ projectId }) {
          const [what, arg] = projectId.split(":");
          let publicAddress = String(projectId.length);
          if (what === "panic") throw new Error("the handler crashed on purpose");
          if (what === "missing") throw new ConnectError("not_found", "no such project");
          if (what === "block") for (const end = Date.now() + Number(arg); Date.now() < end; );
          if (what === "wait") await sleep(Number(arg));
          if (what === "print") console.log("noise from a handler");
          if (what === "size") publicAddress = "x".repeat(Number(arg));
          if (what === "name") publicAddress = cfg.name;
          return { publicAddress };
        },
      }),
      service(BuildCacheService, {
        async *blobGet(req, ctx) {
          const chunk = (s: string) => ({ part: { case: "chunk" as const, value: new TextEncoder().encode(s) } });
          yield { part: { case: "info" as const, value: {} } };
          const key = req.key?.key;
          if (key === "panic") throw new Error("the stream crashed on purpose");
          while (key === "endless" && !ctx.signal.aborted) {
            yield chunk("x");
            await sleep(50);
          }
          for (let i = 0; i < Number(key); i++) yield chunk(String(i));
        },
      }),
    ],
  };
});
