// The in-browser answer to "which nodes fit" (?mock=1), over the machines of
// ../nodes/mock.ts and their GPUs. A short version of core/nodematch: every type of
// need, wishes and measurements in order, without held amounts. What they have
// moves a little, as it does in life.
import { ApiError } from "@/api/api";
import { parseBytes } from "@/forms/validate";
import { mockGpus } from "@/gpu/mock";
import type { GpuView } from "@/gpu/api";
import { bytes } from "@/lib/format";
import { SERVER, type Node } from "@/nodes/api";
import { describe, ONLY_BUILDS, onlyBuilds } from "@/nodes/logic";
import { mockNodes } from "@/nodes/mock";
import type { Measurement, Need, Needs, NeedsApi, NodeMatch } from "./api";
import { boundsOf, listOf } from "./logic";

type Verdict = { state: "fits" | "later" | "never"; why: string };
interface Machine {
  n: Node;
  name: string;
  gpus: GpuView[];
}
const FITS: Verdict = { state: "fits", why: "" };
const later = (why: string): Verdict => ({ state: "later", why });
const never = (why: string): Verdict => ({ state: "never", why });
const size = (n: number) => bytes(n).replace(/([a-z]+)$/, (u) => ` ${u.toUpperCase().replace(/^(.)B$/, "$1iB")}`);

/** -1 to 1, slowly and another way for each. */
const drift = (key: string, now = Date.now()) => Math.sin(now / 9_000 + [...key].reduce((a, c) => a + c.charCodeAt(0), 0));

const has = {
  ramFree: ({ n }: Machine) => [(n.usage?.memoryAvailable ?? 0) * (1 + 0.03 * drift(n.id)), n.usage?.memoryTotal ?? 0],
  swapFree: ({ n }: Machine) => [n.usage?.swapFree ?? 0, n.usage?.swapTotal ?? 0],
  cpuFree: ({ n }: Machine) => [Math.max(0, (n.usage?.cpuCores ?? 0) - (n.usage?.load ?? 0) * (1 + 0.1 * drift(n.id))), n.usage?.cpuCores ?? 0],
  diskFree: ({ n }: Machine) => [n.usage?.diskFree ?? 0, n.usage?.diskTotal ?? 0],
  diskIOFree: ({ n }: Machine) => [82 + 12 * drift(`${n.id}d`), 100],
  networkFree: ({ n }: Machine) => [88 + 9 * drift(`${n.id}n`), 100],
  gpuFree: ({ gpus }: Machine) => [gpus.filter((g) => g.state === "free").length, 0],
  gpuMemoryFree: ({ gpus }: Machine) => [Math.max(0, ...gpus.filter((g) => g.state === "free").map((g) => g.memoryBytes ?? 0)), Math.max(0, ...gpus.map((g) => g.memoryBytes ?? 0))],
  fewestSteps: () => [0, 0],
  fastest: () => [0, 0],
} satisfies Record<Measurement, (m: Machine) => number[]>;
const WHAT: Record<Measurement, string> = { ramFree: "memory free", swapFree: "swap free", cpuFree: "processor free", diskFree: "disk space free", diskIOFree: "time of the disk free", networkFree: "network free", gpuFree: "GPUs free", gpuMemoryFree: "GPU memory free", fewestSteps: "room", fastest: "speed" };

function enough(amount: string | number, read: (t: string) => number | null, say: (n: number) => string, [free, total]: number[], ofAll: boolean, what: string): Verdict {
  const { op, a, b } = boundsOf(amount);
  const lo = op === "max" ? 0 : (read(a) ?? 0);
  const hi = op === "min" ? Infinity : (read(op === "max" ? a : b) ?? Infinity);
  if (lo > total! * (ofAll ? 1.08 : 1)) return never(`Too little ${what}: it has ${say(total!)} in all, and ${say(lo)} is needed`);
  if (ofAll) return hi < total! ? never(`Too much ${what}: it has ${say(total!)}, and at most ${say(hi)} is wanted`) : FITS;
  if (free! < lo) return later(`Not enough ${what}: ${say(free!)} free, and ${say(lo)} is needed`);
  return free! > hi ? later(`More ${what} is free than wanted: ${say(free!)}, and at most ${say(hi)} may be`) : FITS;
}

const CONTAINED = (is: string[], not: string[], mine: string[]) => ({ out: not.find((x) => mine.includes(x)), ok: !is.length || is.some((x) => mine.includes(x)) });

function meets(x: Need, m: Machine): Verdict {
  const { n, gpus } = m;
  const count = (t: string) => Number(t);
  const cores = (c: number) => `${+c.toFixed(1)} ${c === 1 ? "core" : "cores"}`;
  switch (x.type) {
    case "ram": {
      const swap = x.includeSwap ? has.swapFree(m) : [0, 0];
      const ram = has.ramFree(m);
      return enough(x.amount ?? "", parseBytes, size, [ram[0]! + swap[0]!, ram[1]! + swap[1]!], x.of === "total", x.includeSwap ? "memory and swap" : "memory");
    }
    case "cpu":
      if (x.arch && x.arch !== n.arch) return never(`Its processor is ${n.arch}, and it needs ${x.arch}`);
      return x.cores === undefined ? FITS : enough(x.cores, count, cores, has.cpuFree(m), x.of === "total", "processor");
    case "disk":
      if (x.kind === "hdd") return never("Its disk is an SSD, and it needs an HDD");
      if (x.volume && n.id !== SERVER) return never(`The volume ${x.volume} is not there`);
      return x.free === undefined ? FITS : enough(x.free, parseBytes, size, has.diskFree(m), false, x.volume ? `space in the volume ${x.volume}` : "disk space");
    case "load": {
      const [free, total] = has.cpuFree(m);
      const busy = 100 - (100 * free!) / (total || 1);
      return busy < parseFloat(x.below ?? "100") ? FITS : later(`Its processor is ${Math.round(busy)}% busy, and it has to be below ${x.below}`);
    }
    case "gpu": {
      const want = parseFloat(String(x.count ?? 1));
      const what = x.model ?? "GPU";
      const fit = gpus.filter((g) => (!x.model || g.model.toLowerCase().includes(x.model.toLowerCase())) && (x.memory === undefined || enough(x.memory, parseBytes, size, [0, g.memoryBytes ?? 0], true, "").state === "fits"));
      const free = x.status === "any" ? fit : fit.filter((g) => g.state === "free");
      if (!gpus.length) return never("It has no GPU");
      if (fit.length < want) return never(`${want} × ${what} is needed, and it has ${fit.length}`);
      return free.length >= want ? FITS : later(`${fit.length - free.length} of ${fit.length} × ${what} in use, and ${want} has to be free`);
    }
    case "node": {
      const c = CONTAINED(listOf(x.is), listOf(x.not), [m.name, n.id]);
      return c.out ? never("It is left out") : c.ok ? FITS : never(`Only ${listOf(x.is).join(" or ")} may be used`);
    }
    case "region": {
      const c = CONTAINED(listOf(x.is), listOf(x.not), n.region ? [n.region] : []);
      return c.out ? never(`It is in ${c.out}, which is left out`) : c.ok ? FITS : never(`It is in ${n.region ?? "no region"}, not in ${listOf(x.is).join(" or ")}`);
    }
    case "label": {
      const c = CONTAINED(listOf(x.is).map((l) => l.toLowerCase()), listOf(x.not).map((l) => l.toLowerCase()), n.labels ?? []);
      return c.out ? never(`It has the label ${c.out}`) : c.ok ? FITS : never(`It does not have the label ${listOf(x.is).join(" or ")}`);
    }
    case "near":
      return n.id === SERVER ? FITS : never(`${x.service} is on another machine`);
    default:
      return never(`No machine did the step ${x.same} yet`);
  }
}

const out = (n: Node): Verdict | undefined => (!n.server && onlyBuilds(n) ? never(ONLY_BUILDS) : n.usable ? undefined : later(n.stale ? "It is unreachable: nothing was heard from it" : n.cordoned ? "It is closed for new work" : `It is ${describe(n, Date.now()).word.toLowerCase()}`));

function against(needs: Needs, m: Machine): Verdict {
  const all = [out(m.n) ?? FITS, ...(needs.required ?? []).map((x) => meets(x, m))];
  return all.find((v) => v.state === "never") ?? all.find((v) => v.state === "later") ?? FITS;
}

/** The best of those left, and why each other one is behind it: bands against the best, never in pairs. */
function best(needs: Needs, list: Machine[]): { first: Machine; by: string; lost: Map<Machine, string> } {
  const o = needs.preferOptions ?? {};
  const lost = new Map<Machine, string>();
  let left = list;
  let by = "";
  for (const w of needs.prefers ?? []) {
    const score = (m: Machine) => {
      if (typeof w !== "string") return meets(w, m).state === "fits" ? 1 : 0;
      const [free, total] = has[w](m);
      return o.resourcesFreeType === "amount" || !total ? free! : (100 * free!) / total;
    };
    const top = left.reduce((a, m) => (score(m) > score(a) ? m : a));
    const pct = parseFloat(o.significant ?? "10");
    const apart = typeof w !== "string" || w === "gpuFree" ? 0 : o.resourcesFreeType !== "amount" ? pct : o.significant?.endsWith("b") ? (parseBytes(o.significant) ?? 0) : (score(top) * pct) / 100;
    const say = (m: Machine) => (w === "gpuFree" ? String(score(m)) : o.resourcesFreeType === "amount" && w !== "cpuFree" && w !== "diskIOFree" && w !== "networkFree" ? size(score(m)) : `${Math.round(score(m))}%`);
    for (const m of left) if (score(m) < score(top) - apart) lost.set(m, typeof w === "string" ? `${say(m)} ${WHAT[w]}, and ${top.name} has ${say(top)}` : meets(w, m).why.replace(/^./, (c) => `Not as preferred: ${c.toLowerCase()}`));
    const next = left.filter((m) => !lost.has(m));
    if (next.length < left.length && !by) by = typeof w === "string" ? `has the most ${WHAT[w]}: ${say(top)}` : "has what is preferred";
    left = next;
  }
  const first = left[0]!;
  for (const m of left.slice(1)) lost.set(m, `As good as ${first.name}, and it was chosen later`);
  return { first, by: by || (list.length > 1 ? "is as good as the others, and waited the longest" : "is the only one that fits"), lost };
}

export function mockNeeds(): NeedsApi {
  return {
    async match(needs): Promise<NodeMatch> {
      const gpus = await mockGpus().list(false);
      const labels = needs.required?.findIndex((x) => x.type === "gpu" && x.status !== "any") ?? -1;
      if (labels >= 0 && needs.required!.some((x, i) => i > labels && x.type === "gpu" && x.status !== "any"))
        throw new ApiError(422, "What is needed has a mistake", "There are two needs for a free GPU, and it is not clear whether one card may be both. Write them as one, with count, model and memory", "needs_invalid");
      const machines = mockNodes().machines().map((n): Machine => ({ n, name: n.id === SERVER ? "server" : n.name, gpus: gpus.find((g) => g.node === n.id)?.gpus ?? [] }));
      const seen = machines.map((m) => ({ m, v: against(needs, m) }));
      let fit = seen.filter((x) => x.v.state === "fits").map((x) => x.m);
      const order: NodeMatch["order"] = [];
      const fits = fit.length;
      let reasons = new Map<Machine, string>();
      for (let first = true; fit.length; first = false) {
        const b = best(needs, fit);
        order.push({ id: b.first.n.id, name: b.first.name, state: "fits", reason: first ? `It ${b.by}` : (reasons.get(b.first) ?? "") });
        if (first) reasons = b.lost;
        fit = fit.filter((m) => m !== b.first);
      }
      for (const state of ["later", "never"] as const) for (const { m, v } of seen) if (v.state === state) order.push({ id: m.n.id, name: m.name, state, reason: v.why });
      const state = fits ? "fits" : order.some((x) => x.state === "later") ? "later" : "never";
      return { state, fit: fits, of: machines.length, order, reason: fits ? `${order[0]!.name} is the best.` : "No machine fits now." };
    },
  };
}
