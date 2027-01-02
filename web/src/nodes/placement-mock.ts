// The in-browser placement backend (?mock=1), faithful to core/api
// ops_placement.go, over the machines of ./mock.ts. In production, Web app has
// replicas on two nodes and one that waits, and Redis is on ampere-1 with a
// copy an earlier move left on the server: it can be moved, cancelled and moved
// back. In staging, Postgres and its volume are on attic, which does not
// answer. Remove every node and all of it is gone, as with one machine.
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import { backups } from "@/backups/api";
import { isPausedAsleep } from "@/lib/wake";
import { jsonBytes } from "@/live/frames";
import { NO_GPU_FREE } from "@/mock/data";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { SERVER, type Node } from "./api";
import { describe, ONLY_BUILDS, onlyBuilds } from "./logic";
import { mockNodes } from "./mock";
import type { Look, Move, MovePlan, PlacementApi, ReplicaPlace, SwapHere, VolumeCopy, VolumePlace } from "./placement-api";

const MIN = 60_000;
const H = 60 * MIN;
const D = 24 * H;
const MB = 2 ** 20;
const KEEP = D; // placement.move.keep_old
/** Bytes a second between two machines, for the estimate. */
const SPEED = 60 * MB;
/** Shares of a pretend copy. */
const TICKS = 10;

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const iso = (t: number) => new Date(t).toISOString();

let instance: PlacementApi | null = null;
export function mockPlacement(): PlacementApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockPlacement(server, () => mockNodes().machines()));
}

export function createMockPlacement(server: MockServer, machines: () => Node[], opts: { latency?: number; step?: number } = {}): PlacementApi {
  const latency = opts.latency ?? 160;
  const step = opts.step ?? 900;
  const now = Date.now();
  const wait = () => sleep(latency);
  const name = (n: Pick<Node, "id" | "name">) => (n.id === SERVER ? "server" : n.name);
  const at = (id: string) => machines().find((n) => n.id === id);
  const nameOf = (id: string) => (id === SERVER ? "server" : (at(id)?.name ?? id));
  const only = (n: Node) => !n.server && onlyBuilds(n);
  /** Whether services have more than the server's own machine. */
  const several = () => machines().some((n) => !n.server && !only(n));
  const whyNot = (n: Node) => (n.usable ? (only(n) ? ONLY_BUILDS : undefined) : n.stale ? "It is unreachable: nothing was heard from it" : n.cordoned ? "It is closed for new work" : n.state === "needs_update" ? "It is waiting for an update" : `It is ${describe(n, Date.now()).word.toLowerCase()}`);

  /** Where each volume is; one that is not here is on the server. */
  const leases = new Map<string, { node: string; kept: VolumeCopy[]; move?: Move }>([
    ["vol_redis", { node: "node_ampere", kept: [{ node: SERVER, nodeName: "server", at: iso(now - 6 * H), until: iso(now - 6 * H + KEEP) }] }],
    ["vol_pg", { node: "node_attic", kept: [] }],
  ]);
  const lease = (vol: string) => {
    const l = leases.get(vol) ?? { node: SERVER, kept: [] };
    leases.set(vol, l);
    return l;
  };

  const resources = (env: string) => server.state.resources[env] ?? [];
  const owner = (env: string, vol: string) => resources(env).find((r) => r.volumes.some((v) => v.id === vol));
  const volumesOf = (env: string, vol: string) => {
    const r = owner(env, vol);
    if (r) return r.volumes.map((v) => ({ id: v.id, name: v.name, bytes: v.usedBytes }));
    const own = resources(env).find((x) => x.id === vol);
    if (!own) throw new ApiError(404, "No such volume", `${vol} is not in this environment: it was deleted.`, "not_found");
    return [{ id: own.id, name: own.name, bytes: own.usedBytes ?? 0 }];
  };

  const looked = (here: string | undefined, why: (n: Node) => string | undefined): Look[] =>
    machines().map((n) => ({ node: n.id, name: name(n), region: n.region, ok: n.id === here || (!whyNot(n) && !why(n)), reason: n.id === here ? "Picked" : (whyNot(n) ?? why(n) ?? "It could take it too, and has less memory free") }));
  const placed = (replica: number, node: string, reason: string, more: Partial<ReplicaPlace> = {}, why: (n: Node) => string | undefined = () => undefined): ReplicaPlace => {
    const n = at(node);
    const gone = !!n?.stale;
    return { replica, node, nodeName: nameOf(node), region: n?.region, state: gone ? "unreachable" : "placed", reason, at: iso(now - 2 * H), looked: looked(node, why), ...(gone && { goneSince: n!.lastSeen }), ...more };
  };

  function replicas(r: Resource, deployment: string): ReplicaPlace[] {
    const vol = r.volumes[0];
    if (vol) {
      const on = nameOf(lease(vol.id).node);
      return [placed(0, lease(vol.id).node, `Its volume ${vol.name} is on ${on}`, {}, () => `Its volume is on ${on}, and only one machine may write a volume.`)];
    }
    if (r.id === "res_studio") return [{ replica: 0, state: "waiting", reason: NO_GPU_FREE, looked: looked(undefined, (n) => (n.id === SERVER ? "1 RTX 4090 needed, and it has 0 of 2 free (used by Ollama and a dev box)" : n.id === "node_rack2" ? "1 RTX 4090 needed, and it has Radeon RX 7900 XTX" : n.id === "node_edge" ? "1 RTX 4090 needed, and it has Arc A770" : "1 RTX 4090 needed, and it has no GPU")) }];
    if (r.id === "res_voice" && at("node_rack2")) return [placed(0, "node_rack2", "It is the only node with an AMD GPU.")];
    if (r.id !== "res_web" || !at("node_ampere")) return [placed(0, SERVER, "No other replica of the service is on it.")];
    const spread = (n: Node) => (n.id === SERVER || n.id === "node_ampere" ? "Has 1 of its replicas already" : undefined);
    const [first, second] = [placed(0, SERVER, "No other replica of the service is on it.", {}, spread), placed(1, "node_ampere", "No other replica of the service is on it.", deployment === "dep_web_5" ? { movedFrom: "attic" } : {}, spread)];
    const small = (n: Node) => (n.region === "us-east" ? "Not enough memory: 380 MB free, and it needs 512 MB" : `It is in ${n.region ?? "no region"}, and this replica belongs in us-east`);
    return [first, second, { replica: 2, state: "waiting", reason: "No node can take it now. ampere-1: not enough memory", looked: looked(undefined, small) }];
  }

  const place = (id: string, vol: string): VolumePlace => {
    const l = lease(id);
    const n = at(l.node);
    return { id, name: vol, node: l.node, nodeName: nameOf(l.node), state: l.move ? "moving" : n?.stale ? "unreachable" : "ready", since: n?.stale ? n.lastSeen : undefined, kept: l.kept, move: l.move };
  };

  /** The newest backup of a volume or its service, by the backups mock. */
  async function newest(env: string, vol: string) {
    for (const id of [owner(env, vol)?.id, vol]) {
      if (!id) continue;
      const b = (await backups.backups({ environmentId: env, resourceId: id, limit: 20 }).catch(() => undefined))?.items.find((x) => x.state === "succeeded");
      const at = b?.finishedAt ?? b?.startedAt;
      if (b && at) return { id: b.id, at };
    }
    return undefined;
  }

  /** What Automatic is on each machine it runs on (core/deploy/memory_swap.go). */
  function swapOf(id: string): SwapHere[] {
    const env = Object.keys(server.state.resources).find((e) => resources(e).some((r) => r.id === id));
    const r = env ? resources(env).find((x) => x.id === id) : undefined;
    const paused = isPausedAsleep(r?.status?.state, r?.status?.message);
    if (!r || (r.status?.state !== "active" && !paused)) return [];
    const holds = r.kind !== "service" && r.kind !== "function";
    return [...new Set(replicas(r, "").flatMap((p) => p.node ?? []))].flatMap((node) => {
      const n = at(node);
      if (!n) return [];
      const managedBy = n.swap ?? "kild";
      const totalBytes = n.usage?.swapTotal ?? 0;
      return { node: nameOf(node), managedBy, totalBytes, paused, memoryBytes: (paused ? 20 : 180) * MB, usedBytes: paused ? 290 * MB : 0, autoBytes: managedBy === "system" ? -1 : holds || !totalBytes ? 0 : 256 * MB };
    });
  }

  async function plan(env: string, vol: string): Promise<MovePlan> {
    const volumes = volumesOf(env, vol).map((v) => ({ ...v, files: 1200, sent: 0 }));
    const l = lease(vol);
    const r = owner(env, vol);
    const from = at(l.node);
    const bytes = volumes.reduce((a, v) => a + v.bytes, 0);
    return {
      volumeId: vol,
      volumes,
      service: r?.name,
      serviceId: r?.id,
      from: l.node,
      fromName: nameOf(l.node),
      lost: !!from?.stale,
      since: from?.stale ? from.lastSeen : undefined,
      running: r?.status?.state === "active" && !from?.stale,
      bytes,
      copySeconds: Math.max(2, Math.ceil(bytes / SPEED)),
      downSeconds: 14,
      keepSeconds: KEEP / 1000,
      move: l.move,
      backup: from?.stale ? await newest(env, vol) : undefined,
      targets: machines().map((n) => {
        const kept = l.kept.find((k) => k.node === n.id);
        const why = n.id === l.node ? "It is there already" : (whyNot(n) ?? (n.usage && n.usage.diskFree < bytes ? "Not enough free disk" : undefined));
        return { node: n.id, name: name(n), fits: !why, why, kept: kept && { node: n.id, at: kept.at, until: kept.until ?? "", fence: 1 } };
      }),
    };
  }

  const say = (m: Move, patch: Partial<Move>) => {
    Object.assign(m, patch);
    server.publish(`env.${m.environmentId}`, "volume.move.updated", m.id, { case: "json", value: jsonBytes(m) });
  };

  /** A move, a step at a time; what a cancel asks for is done at the next one. */
  async function run(m: Move) {
    const undone = async () => {
      if (!m.cancelled) return false;
      say(m, { state: "undoing", message: `Going back to ${m.fromName}` });
      await sleep(step);
      for (const v of m.volumes) lease(v.id).move = undefined;
      say(m, { state: "failed", finishedAt: iso(Date.now()), message: `Nothing was moved: it was cancelled. It is on ${m.fromName} as before, with its data` });
      return true;
    };
    if (m.data === "copy")
      for (let i = 1; i <= TICKS; i++) {
        await sleep(step);
        if (await undone()) return;
        say(m, { volumes: m.volumes.map((v) => ({ ...v, sent: Math.round((v.bytes * i) / TICKS) })) });
      }
    const steps: Partial<Move>[] = [
      ...(m.serviceId ? [{ state: "stopping", stoppedAt: "now", message: `Stopping ${m.service} on ${m.fromName}` } as const] : []),
      ...(m.data === "copy" ? [{ state: "finishing", message: "Copying what changed since" } as const] : []),
      { state: "switching", message: `Handing it over to ${m.toName}` },
      ...(m.serviceId ? [{ state: "starting", message: `Starting it on ${m.toName}` } as const, { state: "opening", message: `Runs on ${m.toName}: switching traffic`, servingAt: "now" } as const] : []),
    ];
    for (const s of steps) {
      if (await undone()) return;
      say(m, { ...s, ...(s.stoppedAt && { stoppedAt: iso(Date.now()) }), ...(s.servingAt && { servingAt: iso(Date.now()) }) });
      await sleep(step * 2);
    }
    for (const v of m.volumes) {
      const l = lease(v.id);
      // What a service did not start from may be newer than what it did: only a person deletes that.
      const old: VolumeCopy = { node: m.from, nodeName: m.fromName, at: iso(Date.now()), until: m.data === "copy" ? iso(Date.now() + KEEP) : undefined };
      Object.assign(l, { node: m.to, move: undefined, kept: [...l.kept.filter((k) => k.node !== m.to && k.node !== m.from), old] });
    }
    const down = m.stoppedAt && m.servingAt ? `, stopped for ${Math.round((Date.parse(m.servingAt) - Date.parse(m.stoppedAt)) / 1000)}s` : "";
    say(m, { state: "done", finishedAt: iso(Date.now()), message: `Moved from ${m.fromName} to ${m.toName}${down}` });
  }

  return {
    async options() {
      await wait();
      const on = several();
      const all = on ? machines() : [];
      const regions = [...new Set(all.flatMap((n) => n.region || []))].sort();
      return clone({
        on,
        strategy: "spread" as const,
        nodes: all.map((n) => ({ id: n.id, name: name(n), region: n.region, labels: n.labels, arch: n.arch, usable: !whyNot(n), reason: whyNot(n), noPorts: (n.id !== "server" && !n.carriesPorts) || undefined })),
        regions: regions.map((r) => ({ name: r, nodes: all.filter((n) => n.region === r).length, usable: all.filter((n) => n.region === r && !whyNot(n)).length })),
      });
    },
    async environment(env) {
      await wait();
      const on = several();
      const live = server.state.deployments.filter((d) => d.environmentId === env && (d.state === "active" || d.state === "deploying"));
      const list = resources(env);
      return clone({
        on,
        services: on
          ? live.flatMap((d) => {
              const r = list.find((x) => x.id === d.resourceId);
              return r ? [{ deploymentId: d.id, resourceId: r.id, replicas: replicas(r, d.id), volumes: r.volumes.map((v) => place(v.id, v.name)) }] : [];
            })
          : [],
        volumes: on ? list.filter((r) => r.kind === "volume" && r.usedBytes).map((r) => place(r.id, r.name)) : [],
      });
    },
    async swap(id) {
      await wait();
      return swapOf(id);
    },
    async plan(env, vol) {
      await wait();
      return clone(await plan(env, vol));
    },
    async move(env, vol, body, confirm) {
      await wait();
      const p = await plan(env, vol);
      const to = p.targets.find((t) => (body.to ? t.node === body.to || t.name === body.to : t.fits));
      const data = body.data || "copy";
      const own = p.volumes.find((v) => v.id === vol)!.name;
      if (p.move) throw new ApiError(409, "It is on its way already", `${own} moves to ${p.move.toName} now. Wait for it, or cancel it.`, "conflict");
      if (!to?.fits) throw new ApiError(422, `${own} cannot go to ${to?.name ?? body.to}`, `${to?.why ?? "There is no such node"}.`, "invalid");
      if (data === "copy" && p.lost) throw new ApiError(422, `${p.fromName} does not answer`, `So the data of ${own} cannot be copied from it. Bring it back, or start from a backup on ${to.name}.`, "invalid");
      if (confirm !== (data === "empty" ? own : "true")) throw new ApiError(428, "Confirmation required", `Repeat the request with ?confirm=${data === "empty" ? own : "true"}.`, "confirmation_required");
      if (data === "backup") {
        const id = body.backupId ?? p.backup?.id;
        if (!id) throw new ApiError(409, "There is no backup to start from", `Bring ${p.fromName} back, or start over with an empty volume.`, "no_backup");
        return { restore: await backups.createRestore({ backupId: id, targetEnvironmentId: env, targetResourceId: owner(env, vol)?.id ?? vol }) };
      }
      const m: Move = {
        id: `mov_${Math.random().toString(36).slice(2, 10)}`, environmentId: env, projectId: server.state.environments.find((e) => e.id === env)?.projectId ?? "", volumeId: vol, volumes: p.volumes,
        service: p.service, serviceId: p.serviceId, from: p.from, fromName: p.fromName, to: to.node, toName: to.name, data, state: data === "copy" ? "copying" : "stopping", tries: 1, startedAt: iso(Date.now()),
        message: data === "copy" ? `Copying from ${p.fromName} to ${to.name} while it runs` : `Handing it over to ${to.name}`,
      };
      for (const v of p.volumes) lease(v.id).move = m;
      void run(m);
      return { move: clone(m) };
    },
    async cancel(_, vol) {
      await wait();
      const m = lease(vol).move;
      if (!m) throw new ApiError(409, "Nothing to cancel", "Its move has ended.", "conflict");
      if (m.state === "opening") throw new ApiError(409, "Too late to cancel", `It runs on ${m.toName} already. Move it back instead.`, "conflict");
      m.cancelled = true;
      return clone(m);
    },
    async deleteCopy(_, vol, node) {
      await wait();
      const l = lease(vol);
      l.kept = l.kept.filter((k) => k.node !== node);
    },
  };
}
