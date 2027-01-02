// The in-browser GPU backend (?mock=1), faithful to core/api ops_gpu.go over the
// machines of nodes/mock.ts. The server has two RTX 4090, one for Ollama and one
// for a dev box, so Image studio waits for one. rack-2 has an RX 7900 XTX that
// Voice relay does not use and one that stopped working. edge has Intel cards: one
// is free, one is kept for Pumpkin while it starts again. ampere-1 has none.
// Side quest may use GPUs; in Example an admin has to allow them first.
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import { metricsStore } from "@/live/stores";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { SERVER } from "@/nodes/api";
import { mockNodes } from "@/nodes/mock";
import type { GpuMachine, GpuModel, GpusApi, GpuUse, GpuValue, GpuView } from "./api";
import { gpuCount, isModel } from "./logic";

const GIB = 2 ** 30;
const HOURS = 60;
const OFF = "GPUs are off for this backend. An admin can turn them on in Settings, Components, this backend, under GPUs";
const OUT = "an admin took it out of use, in the settings of this backend (gpuExclude)";
const BROKEN = "its driver does not answer: the kernel reset the card and it did not come back. Look at the machine's log with sudo dmesg | grep amdgpu, and restart the machine: sudo reboot";
const NONE = "no GPU was found in this machine. If it has one, look whether the system sees it: lspci | grep -Ei 'vga|3d|display'";

interface Card {
  node: string;
  id: string;
  vendor: GpuView["vendor"];
  model: string;
  memory: number;
  byName?: boolean;
  /** The service that has it. */
  by?: string;
  kept?: boolean;
  broken?: string;
}
const CARDS: Card[] = [
  { node: SERVER, id: "nvidia.com/gpu=GPU-1f9a2c3e-77d1-4e0a-9a51-0c2f6b1d9e01", vendor: "nvidia", model: "GeForce RTX 4090", memory: 23.99, by: "res_ollama" },
  { node: SERVER, id: "nvidia.com/gpu=GPU-6b0e8d54-20c7-4b1f-8f6e-5a7c3e2b4d02", vendor: "nvidia", model: "GeForce RTX 4090", memory: 23.99, by: "devbox" },
  { node: "node_rack2", id: "amd.com/gpu=0000:43:00.0", vendor: "amd", model: "Radeon RX 7900 XTX", memory: 23.98, by: "res_voice" },
  { node: "node_rack2", id: "amd.com/gpu=0000:83:00.0", vendor: "amd", model: "Radeon RX 7900 XTX", memory: 23.98, broken: BROKEN },
  { node: "node_edge", id: "intel.com/gpu=0000:03:00.0", vendor: "intel", model: "Arc A770", memory: 15.9 },
  { node: "node_edge", id: "intel.com/gpu=0000:07:00.0", vendor: "intel", model: "Arc A770", memory: 15.9, by: "res_pumpkin", kept: true },
  { node: "node_edge", id: "intel.com/gpu=0000:00:02.0", vendor: "intel", model: "UHD Graphics 770", memory: 0, byName: true },
];
const FOR_ALL = "prj_sidequest";

let instance: GpusApi | null = null;
export function mockGpus(): GpusApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockGpus(server));
}

function createMockGpus(server: MockServer): GpusApi {
  const wait = <T,>(v: T) => new Promise<T>((r) => setTimeout(() => r(v), 140));
  const backend = () => server.state.components.find((c) => c.component === "c/container" && c.enabled && c.configSchema.properties?.gpu)?.config;
  const on = (node: string) => node !== SERVER || backend()?.gpu === true;
  const out = (c: Card) => c.node === SERVER && ((backend()?.gpuExclude as string[] | undefined) ?? []).includes(c.id);
  const service = (id: string): Resource | undefined => Object.values(server.state.resources).flat().find((r) => r.id === id);
  const holder = (c: Card) => (c.by === "devbox" ? { name: "A dev box" } : c.by ? service(c.by) : undefined);

  function holderOf(c: Card, history?: boolean): GpuUse | undefined {
    if (c.by === "devbox") return { name: "A dev box", idle: false };
    const r = c.by ? service(c.by) : undefined;
    if (!r) return undefined;
    const ids = { name: r.name, resourceId: r.id, environmentId: r.environmentId, projectId: server.state.environments.find((e) => e.id === r.environmentId)?.projectId };
    if (c.kept) return { ...ids, idle: false };
    const idle = r.id === "res_voice";
    const w = metricsStore.get(r.id);
    const i = w.latest();
    const percent = idle ? 0 : i >= 0 && w.gpu[i] ? w.gpu[i] : 62;
    return {
      ...ids,
      idle,
      percent,
      memoryUsedBytes: idle ? 0.4 * GIB : i >= 0 && w.gpuMem[i] ? w.gpuMem[i] : 18.2 * GIB,
      temperature: idle ? 38 : 64 + Math.round(percent / 20),
      ...(history && { history: Array.from({ length: HOURS }, (_, k) => (idle ? 0 : Math.max(4, 55 + 30 * Math.sin(k / 5) + 12 * Math.sin(k * 1.7)))) }),
    };
  }

  const view = (c: Card, history?: boolean): GpuView => {
    const takenOut = out(c);
    const u = holderOf(c, history);
    return {
      id: c.id,
      vendor: c.vendor,
      model: c.model,
      memoryBytes: c.memory ? c.memory * GIB : undefined,
      byName: !!c.byName,
      takenOut,
      state: u ? (c.kept ? "reserved" : "used") : c.broken || takenOut ? "broken" : "free",
      reason: takenOut ? OUT : c.broken,
      use: u,
    };
  };

  const machines = (history?: boolean): GpuMachine[] =>
    mockNodes()
      .machines()
      .filter((n) => n.id === SERVER || n.id === "node_ampere" || CARDS.some((c) => c.node === n.id))
      .map((n) => {
        const gpus = on(n.id) ? CARDS.filter((c) => c.node === n.id).map((c) => view(c, history)) : [];
        const reason = !on(n.id) ? OFF : gpus.length ? undefined : NONE;
        return { node: n.id, name: n.id === SERVER ? "server" : n.name, on: on(n.id), ready: !reason, reason, gpus };
      });

  const fits = (c: Card, v: GpuValue) => (!v.vendor || v.vendor === c.vendor) && (v.model ? isModel(v.model, { ...c, memoryBytes: c.memory * GIB }) : !c.byName);

  return {
    list: (history) => wait(machines(history)),
    options: async (project, { service: id, replicas = 0, ...v }) => {
      const r = id ? service(id) : undefined;
      if (project !== FOR_ALL && server.state.settings["gpu.allowed"] !== true)
        return wait({
          allowed: false,
          why: `This project may not use GPUs. An admin can allow it for all projects in Settings, GPUs, or for this one alone: kild config set gpu.allowed true --scope project --id ${project}${gpuCount(r?.config) ? ". What has a GPU now goes on until it starts again: with its next deployment, or when it wakes up" : ""}`,
          models: [],
          fit: 0,
        });
      if (id && !r) throw new ApiError(404, "No such service", `${id} is not in this project: it was deleted.`, "not_found");
      const names = new Map(mockNodes().machines().map((n) => [n.id, n.id === SERVER ? "server" : n.name]));
      const here = CARDS.filter((c) => names.has(c.node) && on(c.node) && !out(c) && !c.broken);
      const models: GpuModel[] = [];
      for (const c of here) {
        let m = models.find((x) => x.model === c.model);
        if (!m) models.push((m = { vendor: c.vendor, model: c.model, memoryBytes: c.memory ? c.memory * GIB : undefined, byName: !!c.byName, total: 0, free: 0, own: 0, nodes: [] }));
        m.total++;
        if (!c.by) m.free++;
        else if (c.by === id) m.own++;
        const name = names.get(c.node)!;
        if (!m.nodes.includes(name)) m.nodes.push(name);
      }
      models.sort((a, b) => Number(a.byName) - Number(b.byName) || (b.memoryBytes ?? 0) - (a.memoryBytes ?? 0));
      const n = Math.max(1, replicas || Number(r?.config?.replicas) || 1);
      const each = Math.max(1, v.count ?? 0);
      const all = here.filter((c) => fits(c, v));
      const mine = all.filter((c) => !c.by || c.by === id).length;
      const fit = Math.min(n, Math.floor(mine / each));
      const note = () => {
        if (!v.count && models.length) return undefined;
        if (!here.length) return "No machine can run it now, so it waits and starts by itself once one can. server: 1 GPU needed, and it has no GPU.";
        const makers = new Set(all.map((c) => c.vendor));
        if (!v.vendor && !v.model && makers.size > 1 && new Set(all.map((c) => c.node)).size === 1) return "Cards of more than one maker: choose the maker or the model in the service's GPU setting.";
        if (!fit) {
          const by = all.map((c) => holder(c)?.name).filter(Boolean);
          return `No machine can run it now, so it waits and starts by itself once one can. server: ${each} ${v.model || (each > 1 ? "GPUs" : "GPU")} needed, and it has ${mine} of ${all.length} free${by.length ? ` (used by ${[...new Set(by)].join(" and ")})` : ""}.`;
        }
        if (fit < n) return `Only ${fit} of its ${n} replicas can have their GPUs now. The others wait, and start by themselves once a GPU is free.`;
        return Math.floor(mine / each) < 2 * n ? "Each deployment has a short gap: there are not enough GPUs for two versions at once, so the old one is stopped before the new one starts." : undefined;
      };
      return wait({ allowed: true, models, fit, note: note() });
    },
  };
}
