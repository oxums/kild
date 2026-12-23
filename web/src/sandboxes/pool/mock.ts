// The in-browser warm pool (?mock=1), like core/sandbox/pool.go: templates in
// every state, and machines that start one by one after the slider moved, up to
// each machine's limit. sandbox.pool.snapshots 0 shows the page without warm starts,
// and ?mockPool=off|empty|many|error|loading (web/README.md) the states time does not bring.
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import type { SettingDef } from "@/settings/types";
import type { PoolApi, SandboxPool, SandboxPoolSet, Template } from "./api";

const GiB = 2 ** 30;
const H = 3_600_000;
const MAKING_MS = 20_000;
const ago = (ms: number) => new Date(Date.now() - ms).toISOString();

const pool = { group: "sandbox.pool", scopes: null, client: false } as const;
export const poolMockDefs: SettingDef[] = [
  { key: "sandbox.backend", kind: "string", default: "", title: "Sandbox backend", description: "Container backend instance id sandboxes run on. Empty: the first c/gvisor instance, else c/microvm.", group: "sandbox.backend", scopes: ["workspace", "project", "environment"], client: false, advanced: true, widget: "instance:c" },
  { ...pool, key: "sandbox.pool.snapshots", kind: "int", default: 3, min: 0, max: 100, title: "Snapshots ready", description: "How many copies of a template's disk wait for the next sandboxes. 0: no templates, and every sandbox starts cold." },
  { ...pool, key: "sandbox.pool.running", kind: "int", default: 0, min: 0, max: 100, title: "Machines ready", description: "How many machines per template run already and wait for their sandbox. Each takes memory; see sandbox.pool.max_memory." },
  { ...pool, key: "sandbox.pool.max_memory", kind: "int", default: 10, min: 0, max: 100, unit: "%", title: "Memory for ready machines", description: "The most of a machine's memory that waiting sandboxes may take, counted at their full size." },
  { ...pool, key: "sandbox.snapshot.max_bytes", kind: "int", default: 50 * GiB, min: GiB, max: 2 ** 50, unit: "bytes", title: "Disk for templates", description: "The most disk space the templates of one machine may take. Past it the ones used longest ago are deleted.", group: "sandbox.snapshot" },
];
const FIELDS = { snapshots: "sandbox.pool.snapshots", running: "sandbox.pool.running", maxMemoryPercent: "sandbox.pool.max_memory", maxBytes: "sandbox.snapshot.max_bytes" } as const;

let instance: PoolApi | null = null;
export function mockPool(): PoolApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  const m = createMockPool(server, 120, new URLSearchParams(location.search).get("mockPool"));
  setInterval(m.tend, 900);
  return (instance = m);
}

export function createMockPool(server: MockServer, latency = 120, mode: string | null = null): PoolApi & { tend(): void } {
  const wait = () => new Promise((r) => setTimeout(r, latency));
  const read = (k: keyof typeof FIELDS) => (server.state.settings[FIELDS[k]] ?? poolMockDefs.find((d) => d.key === FIELDS[k])!.default) as number;
  const envs = server.state.environments;
  const template = (id: string, i: number, t: Partial<Template>): Template => {
    const env = envs[i % envs.length];
    return {
      id: `sbtpl_${id}`,
      environmentId: env?.id ?? "",
      projectId: env?.projectId ?? "",
      image: "cr.hf.co/lu2000luk/boxes:base-alpine",
      cpu: 1,
      memoryBytes: GiB,
      network: "isolated",
      backend: "c/microvm",
      state: "ready",
      copies: read("snapshots"),
      inUse: 0,
      waiting: 0,
      served: 0,
      missed: 0,
      sizeBytes: 0.6 * GiB,
      madeAt: ago(5 * H),
      usedAt: ago(H),
      ...t,
    };
  };
  let templates = [
    template("alpine", 0, { served: 9, missed: 1, inUse: 1, lastMiss: "there was no template yet", usedAt: ago(4 * 60_000) }),
    template("node", 0, { image: "node:26-bookworm", memoryBytes: 2 * GiB, cpu: 2, served: 3, missed: 1, sizeBytes: 1.9 * GiB, warmup: "npm ci", warmupError: "npm ci ended with code 1: no package.json in /root", madeAt: ago(30 * H), lastMiss: "all of its copies were taken" }),
    template("ubuntu", 1, { image: "cr.hf.co/lu2000luk/boxes:base-ubuntu", state: "making", making: true, missed: 1, copies: 0, sizeBytes: 0, madeAt: undefined, lastMiss: "there was no template yet" }),
    template("python", 1, { image: "python:3.15-slim", served: 2, missed: 1, lastMiss: "all of its copies were taken", making: true, stale: "its image has a new version", backend: "node_ampere/c/microvm", node: "node_ampere", nodeName: "ampere-1", sizeBytes: 0.9 * GiB, madeAt: ago(120 * H) }),
    template("broken", 0, { image: "ghcr.io/example/agent:latest", state: "failed", copies: 0, sizeBytes: 0, madeAt: undefined, error: "the image has no /bin/sh, which the keep-alive command needs. Set sandbox.command to a program it has" }),
    template("debian", 2, { image: "cr.hf.co/lu2000luk/boxes:base-debian", madeAt: ago(60 * H) }),
  ];
  if (mode === "empty") templates = [];
  if (mode === "many")
    templates.push(
      ...Array.from({ length: 24 }, (_, i) =>
        template(`many${i}`, i, { image: i % 2 ? `node:${i}` : `ghcr.io/example-organisation/platform/agents/image-with-a-very-long-name:nightly-${i}`, served: i * 12_345, missed: i * 77, usedAt: ago(i * H) }),
      ),
    );
  const made = Date.now() + MAKING_MS;
  const nodes = [
    { backend: "c/microvm", name: "Server", total: 64 * GiB },
    { backend: "node_ampere/c/microvm", node: "node_ampere", name: "ampere-1", total: 64 * GiB },
  ];
  const limit = (total: number) => Math.floor((total * read("maxMemoryPercent")) / 100);
  const changed = () => server.publish("nodes", "sandbox.pool.changed", "pool", { case: undefined }, false);

  const tend = () => {
    let any = false;
    for (const t of templates)
      if (t.making && Date.now() >= made) {
        Object.assign(t, { state: "ready", making: undefined, stale: undefined, copies: read("snapshots"), sizeBytes: t.sizeBytes || 0.7 * GiB, madeAt: ago(0) } satisfies Partial<Template>);
        any = true;
      }
    for (const n of nodes) {
      let most = limit(n.total);
      for (const t of templates.filter((x) => x.backend === n.backend)) {
        const want = t.state === "ready" ? Math.min(read("running"), Math.floor(most / t.memoryBytes)) : 0;
        most -= want * t.memoryBytes;
        if (t.waiting === want) continue;
        t.waiting = t.waiting < want ? t.waiting + 1 : want;
        any = true;
      }
    }
    if (any) changed();
  };

  const view = (): SandboxPool => {
    const running = read("running");
    const snapshots = read("snapshots");
    const base = { snapshots, running, maxMemoryPercent: read("maxMemoryPercent"), maxBytes: read("maxBytes") };
    if (!snapshots || mode === "off")
      return { ...base, enabled: false, reason: snapshots ? "Warm starts need a machine with KVM and the MicroVMs component. Add c/microvm in Settings, Components, then choose it as the sandbox backend (sandbox.backend)." : "sandbox.pool.snapshots is 0, so every sandbox starts cold. Set it to 1 or more.", served: 0, missed: 0, nodes: [], templates: [] };
    return structuredClone({
      ...base,
      enabled: true,
      served: templates.reduce((n, t) => n + t.served, 0),
      missed: templates.reduce((n, t) => n + t.missed, 0),
      nodes: nodes.map(({ total, ...n }) => {
        const own = templates.filter((t) => t.backend === n.backend);
        const memoryBytes = own.reduce((sum, t) => sum + t.waiting * t.memoryBytes, 0);
        const short = own.some((t) => t.state === "ready" && t.waiting < running && memoryBytes + t.memoryBytes > limit(total));
        return { ...n, waiting: own.reduce((sum, t) => sum + t.waiting, 0), memoryBytes, memoryLimit: limit(total), memoryFree: total / 2 - memoryBytes, sizeBytes: own.reduce((sum, t) => sum + t.sizeBytes, 0), short: short || undefined };
      }),
      templates,
    });
  };

  return {
    tend,
    async get() {
      if (mode === "loading") return new Promise<never>(() => {});
      await wait();
      if (mode === "error") throw new ApiError(500, "Could not read the pool", "The database is locked by another process. Stop it, then try again.", "internal");
      return view();
    },
    async set(body: SandboxPoolSet) {
      await wait();
      for (const [field, key] of Object.entries(FIELDS)) {
        const value = body[field as keyof typeof FIELDS];
        if (value === undefined) continue;
        const def = poolMockDefs.find((d) => d.key === key)!;
        if (value < def.min! || value > def.max!) throw new ApiError(422, "Not valid", `${def.title} must be between ${def.min} and ${def.max}.`, "invalid");
        server.state.settings[key] = value;
        server.publish("config.instance", "config.changed", key, { case: "json", value: jsonBytes({ key, value, source: "override", ref: { scope: "instance" } }) });
      }
      server.persist();
      return view();
    },
    async removeTemplate(id) {
      await wait();
      if (!templates.some((t) => t.id === id)) throw new ApiError(404, "No such template", `${id} does not exist: it was deleted, or nobody used it for sandbox.snapshot.max_age.`, "not_found");
      templates = templates.filter((t) => t.id !== id);
      changed();
    },
  };
}
