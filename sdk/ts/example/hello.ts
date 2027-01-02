// e/hello-ts: an egress component in TypeScript, the smallest useful one.
//
// Every project gets an l7 path: its TCP is redirected to `port` on the network's
// gateway, where a real component would run its proxy. Paths are kept in the
// instance's state directory, so a project keeps its path across restarts.
//
// Try it:  kild conformance --kind egress node sdk/ts/example/hello.ts
// Package it as a drop-in (see sdk/ts/README.md) to install it on a server.

import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";

import { ConnectError, serve, service } from "@kild/component-sdk";
import { EgressService, PathKind } from "@kild/component-sdk/gen/kild/egress/v1/egress_pb.js";

interface Config {
  port: number;
  publicAddress: string;
}

serve<Config>((env) => {
  const file = env.stateDir ? join(env.stateDir, "paths.json") : "";
  let paths: Record<string, string> = {}; // project → path id
  try {
    if (file) paths = JSON.parse(readFileSync(file, "utf8")) as Record<string, string>;
  } catch {
    // first start: no paths yet
  }
  const save = () => file && writeFileSync(file, JSON.stringify(paths));
  let cfg: Config = { port: 3128, publicAddress: "" };

  return {
    info: {
      id: "e/hello-ts",
      kind: "egress",
      version: "0.1.0",
      displayName: "Hello egress (TypeScript)",
      description: "Example egress component written with @kild/component-sdk.",
      icon: "globe",
      contracts: { egress: ["1.0"] },
      stability: "experimental",
      liveReload: true,
      instanceSchema: {
        type: "object",
        properties: {
          port: { type: "integer", title: "Proxy port", description: "Where project TCP is redirected.", minimum: 1, maximum: 65535, default: 3128 },
          publicAddress: { type: "string", title: "Public address", description: "The address the outside sees, if known.", default: "" },
        },
      },
    },

    configure(c) {
      cfg = { port: c.port ?? 3128, publicAddress: c.publicAddress ?? "" };
      env.log.info("configured", { port: cfg.port });
    },

    validate(c) {
      return c.publicAddress && !/^[0-9a-fA-F:.]+$/.test(c.publicAddress)
        ? [{ path: "/publicAddress", message: "must be an IP address, like 203.0.113.7", code: "format" }]
        : [];
    },

    services: [
      service(EgressService, {
        getCapabilities: () => ({ capabilities: { kinds: [PathKind.L7], stableIp: cfg.publicAddress !== "" } }),
        ensure(req) {
          if (!req.projectId) throw new ConnectError("invalid_argument", "project_id is required");
          paths[req.projectId] ??= `hello-${req.projectId}`;
          save();
          return { path: { id: paths[req.projectId], redirectTcpPort: cfg.port }, publicAddress: cfg.publicAddress };
        },
        release(req) {
          delete paths[req.projectId];
          save();
          return {};
        },
        getStatus: () => ({
          paths: Object.entries(paths).map(([projectId, pathId]) => ({ projectId, pathId, ready: true, publicAddress: cfg.publicAddress })),
        }),
      }),
    ],
  };
});
