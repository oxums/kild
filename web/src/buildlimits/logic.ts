// What a build may use (builder.limits.*, D393): the slider's stops, warnings,
// and what a build that ran out of memory can do about it. No React here.
import { formatHuman, parseHuman } from "@/settings/number-format";
import { parseScope, type ScopeRef } from "@/settings/links";

export const LIMIT_CPU = "builder.limits.cpu";
export const LIMIT_MEMORY = "builder.limits.memory";
export const LIMIT_MAX_CPU = "builder.limits.max_cpu";
export const LIMIT_MAX_MEMORY = "builder.limits.max_memory";
export const LIMIT_KEYS = [LIMIT_MEMORY, LIMIT_CPU, LIMIT_MAX_MEMORY, LIMIT_MAX_CPU] as const;

/** Mirrors core/api BuildLimit. */
export interface BuildLimit {
  value: number;
  setting?: string;
  ref?: ScopeRef;
  asked?: number;
  most?: number;
  machine?: number;
}
export interface BuildLimits {
  cpu: BuildLimit;
  memory: BuildLimit;
  microvm: boolean;
  notes: string[];
  problem?: string;
}

const GB = 1024 ** 3;
/** BuildKit does not work with less (core/build minBuildMemory, minBuildCPU). */
const LEAST = { memory: GB / 2, cpu: 0.25 };
/** Up to here when nobody knows how big the machine is. */
const UNKNOWN = { memory: 64 * GB, cpu: 32 };

export type LimitKind = "cpu" | "memory";
export const kindOf = (key: string): LimitKind => (key.endsWith("cpu") ? "cpu" : "memory");

/**
 * The slider's stops: 1, 2, 4, 8… with the half steps people buy machines in (3, 6,
 * 12), up to all the machine has, then 0 for no limit, at the end where more is.
 */
export function stops(kind: LimitKind, machine: number | undefined): number[] {
  const top = Math.max(machine || UNKNOWN[kind], LEAST[kind]);
  const out: number[] = [];
  for (let v = LEAST[kind]; v < top; v *= 2) {
    out.push(v);
    const half = v * 1.5;
    if (half < top && (kind === "cpu" ? v >= 2 : v >= GB)) out.push(half);
  }
  // 15.6 GB is what a machine sold as 16 GB has: the last stop is the machine itself, without a twin just below it.
  if (out.length > 1 && out.at(-1)! > top * 0.95) out.pop();
  return [...out, top, 0];
}

/** Where a value sits on the slider: 0 is the last stop. */
export function stopOf(list: number[], value: number): number {
  if (value === 0) return list.length - 1;
  let best = 0;
  for (let i = 1; i < list.length - 1; i++) if (Math.abs(Math.log(list[i]! / value)) < Math.abs(Math.log(list[best]! / value))) best = i;
  return best;
}

export const vcpus = (n: number) => `${+n.toFixed(2)} ${n === 1 ? "vCPU" : "vCPUs"}`;
export const amount = (kind: LimitKind, n: number) => (kind === "cpu" ? vcpus(n) : formatHuman(n, "B"));

/** "4", "4 GB", "512mb", "none": undefined when it says nothing. A bare small number of memory is in GB. */
export function parseAmount(kind: LimitKind, text: string): number | undefined {
  const t = text.trim();
  if (!t) return undefined;
  if (/^(0|no|none|no limit|off|unlimited)$/i.test(t)) return 0;
  if (kind === "cpu") {
    const n = Number(t.replace(/\s*v?cpus?$/i, "").replace(",", "."));
    return Number.isFinite(n) && n > 0 ? Math.max(LEAST.cpu, Math.round(n * 4) / 4) : undefined;
  }
  if (/^\d+([.,]\d+)?$/.test(t)) {
    const n = Number(t.replace(",", "."));
    return Math.max(LEAST.memory, Math.round(n < 100_000 ? n * GB : n));
  }
  const n = parseHuman(t.replace(/^(\d+),(\d{1,2})(?!\d)/, "$1.$2"), "B"); // "1,5 GB" is no 15 GB
  return n === undefined ? undefined : n === 0 ? 0 : Math.max(LEAST.memory, n);
}

export function chainOf(scope: string | undefined): { workspaceId?: string; projectId?: string; environmentId?: string } {
  const s = parseScope(scope);
  if (!s?.id) return {};
  return s.scope === "workspace" ? { workspaceId: s.id } : s.scope === "project" ? { projectId: s.id } : s.scope === "environment" ? { environmentId: s.id } : {};
}

/** "at most 2 vCPUs and 4 GB of memory", or null without a limit. */
export function summary(l: BuildLimits): string | null {
  const parts = [l.cpu.value ? vcpus(l.cpu.value) : "", l.memory.value ? `${formatHuman(l.memory.value, "B")} of memory` : ""].filter(Boolean);
  return parts.length ? parts.join(" and ") : null;
}

export function machineText(l: BuildLimits): string | null {
  const parts = [l.cpu.machine ? vcpus(l.cpu.machine) : "", l.memory.machine ? `${formatHuman(l.memory.machine, "B")} of memory` : ""].filter(Boolean);
  return parts.length ? `This machine has ${parts.join(" and ")}.` : null;
}

/** Which limit a failed build ran into and how much that was, from its message (core/build OutOfMemory and vmSigns.explain). */
export function outOfMemory(message: string | undefined): { setting: string; had: number; at?: ScopeRef } | null {
  if (!/The build(?:'s microVM)? ran out of memory/.test(message ?? "")) return null;
  const m = /It (?:may have|has) ([\d.]+ \w+) \((builder\.(?:limits|microvm)\.\w+)(?:, set for the (workspace|project|environment) ([\w-]+))?\)/.exec(message!);
  if (!m) return null;
  return { setting: m[2]!, had: parseHuman(m[1]!, "B") ?? 0, at: m[3] ? { scope: m[3] as ScopeRef["scope"], id: m[4] } : undefined };
}

/** Somebody raised or removed the limit since: deploying again is all there is to do. The message rounds, so a little more is the same. */
export const raisedSince = (l: BuildLimit, had: number) => l.value === 0 || l.value > had * 1.05;

/** The next limit worth a try: twice as much, up to the server's bound and the machine. Null when there is no more. */
export function nextMemory(l: BuildLimit): number | null {
  if (!l.value) return null;
  const next = Math.min(l.value * 2, l.most || Infinity, l.machine || Infinity);
  return next > l.value ? next : null;
}

const ELSEWHERE: Record<string, string> = { actions: "GitHub Actions", gitlab: "GitLab CI", forgejo: "Forgejo Actions" };
/** The service's builder when it builds on somebody else's machines, where no limit from here counts. */
export const elsewhere = (builder: unknown): string | undefined => (typeof builder === "string" ? ELSEWHERE[builder] : undefined);
