// What a build list says in words, and the changes its editor makes.
import type { BuildList, BuildListIn, BuildListUse, BuildListView, BuildMachineOption, BuildWhere, Strategy } from "./api";

export const SERVER = "server";

export const STRATEGIES: readonly { value: Strategy; title: string; text: string }[] = [
  { value: "auto", title: "Auto", text: "Free memory and processor, the service's build cache, and the image's processor together" },
  { value: "resources", title: "More resources available", text: "The machine with the most free memory and processor" },
  { value: "round_robin", title: "Round robin", text: "One after the other" },
  { value: "spare_server", title: "Spare the server", text: "Machines of the image's processor first, and the server last, so that it keeps its power for what it runs" },
];

/** What happens to the build cache of its builds. */
export const CACHES: readonly { value: BuildList["cache"]; title: string; text: string }[] = [
  { value: "keep", title: "Keep on the machine", text: "Each machine has its own" },
  { value: "share", title: "Share between machines", text: "It also goes to the server, and the next machine starts from it" },
  { value: "clear", title: "Clear automatically", text: "Each build starts anew, and its machine deletes what only that service used" },
];

export const strategyTitle = (s: Strategy) => STRATEGIES.find((x) => x.value === s)?.title ?? s;

const ARCH: Record<string, string> = { amd64: "x86-64", arm64: "ARM64", riscv64: "RISC-V" };
export const archTitle = (a: string) => ARCH[a] ?? a;

/** A machine of a list; one that is gone keeps its id as its name. */
export const machineOf = (machines: readonly BuildMachineOption[], id: string): BuildMachineOption => machines.find((m) => m.id === id) ?? { id, name: id, architecture: "", builds: false, onlyBuilds: false, usable: false, reason: "There is no such machine any more", running: 0, memoryFree: -1, memoryTotal: -1, cpuFree: 0, cpuCores: 0 };

export type Draft = Required<Pick<BuildListIn, "name" | "everyMachine" | "pool" | "strategy" | "fallbacks">> & Pick<BuildListIn, "scope" | "scopeId" | "cache">;

/** What a list does with the cache while nobody chose it: one machine has nobody to share with. */
export const cacheOf = (d: Draft) => d.cache ?? (d.everyMachine || d.pool.length + d.fallbacks.length > 1 ? "share" : "keep");

export const draftOf = (l: BuildList): Draft => ({ name: l.name, everyMachine: l.everyMachine, pool: l.pool, strategy: l.strategy, fallbacks: l.fallbacks, cache: l.cache, scope: l.scope, scopeId: l.scopeId });

/** Takes a machine into the pool or out of it. It is in one place only. */
export function togglePool(d: Draft, id: string, on: boolean): Draft {
  return on ? { ...d, pool: [...d.pool.filter((x) => x !== id), id], fallbacks: d.fallbacks.filter((x) => x !== id) } : { ...d, pool: d.pool.filter((x) => x !== id) };
}
export const addFallback = (d: Draft, id: string): Draft => ({ ...d, pool: d.pool.filter((x) => x !== id), fallbacks: [...d.fallbacks.filter((x) => x !== id), id] });

export function move<T>(list: readonly T[], from: number, to: number): T[] {
  const out = [...list];
  const [x] = out.splice(from, 1);
  out.splice(to, 0, x!);
  return out;
}

/** The machines that may become a fallback: those that build and are none yet. The last one of a pool stays there. */
export const fallbackChoices = (d: Draft, machines: readonly BuildMachineOption[]) => machines.filter((m) => m.builds && !d.fallbacks.includes(m.id) && (d.everyMachine || d.pool.length > 1 || !d.pool.includes(m.id)));

/** A name that is not taken: "Copy of Fast", "Copy of Fast 2". */
export function freeName(base: string, taken: readonly string[]): string {
  const has = (n: string) => taken.some((t) => t.toLowerCase() === n.toLowerCase());
  for (let i = 1; ; i++) {
    const n = i === 1 ? base : `${base} ${i}`;
    if (!has(n)) return n;
  }
}

/** "3 projects and 1 service", of what somebody can see and what not. */
export function usedBy(l: Pick<BuildListView, "uses" | "hidden">): string {
  const n = (k: BuildListUse["kind"]) => l.uses.filter((u) => u.kind === k).length;
  const parts = (["workspace", "project", "environment", "service"] as const).flatMap((k) => (n(k) ? [`${n(k)} ${n(k) === 1 ? k : `${k}s`}`] : []));
  if (l.hidden) parts.push(`${l.hidden} you can't see`);
  return parts.length < 2 ? (parts[0] ?? "") : `${parts.slice(0, -1).join(", ")} and ${parts.at(-1)}`;
}

export const quote = (s: string) => (/^[\w.-]+$/.test(s) ? s : `'${s.replaceAll("'", `'\\''`)}'`);
/** The command that makes the same list here again, or elsewhere. */
export function commandOf(l: BuildList, machines: readonly BuildMachineOption[]): string {
  const names = (ids: readonly string[]) => quote(ids.map((id) => machineOf(machines, id).name).join(","));
  return [`kild builds create ${quote(l.name)}`, l.everyMachine ? "--every-machine" : `--pool ${names(l.pool)}`, `--strategy ${l.strategy}`, `--cache ${l.cache}`, l.fallbacks.length ? `--fallback ${names(l.fallbacks)}` : "", l.scopeId ? `--workspace ${l.scopeId}` : ""].filter(Boolean).join(" ");
}

const SECOND = 1000;
/** 1:12, 48 s. */
export const took = (ms: number) => (ms < 60 * SECOND ? `${Math.max(1, Math.round(ms / SECOND))} s` : `${Math.floor(ms / 60 / SECOND)}:${String(Math.round(ms / SECOND) % 60).padStart(2, "0")} min`);

/** How long the last builds took, once there is something to compare. */
export const timesText = (w: Pick<BuildWhere, "times">) => (w.times.length < 2 ? "" : w.times.map((t) => `${took(t.ms)} on ${t.nodeName}${t.emulated ? " (emulated)" : ""}`).join(", "));
