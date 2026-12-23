// Pure helpers of the warm pool card: its words, what machines ready would
// cost, and which backend gives warm starts.
import type { ComponentInstance } from "@/api/types";
import { gib } from "@/canvas/VolumeSize";
import { componentLabel, componentTone } from "@/screens/component-state";
import type { PoolNode, SandboxPool, Template } from "./api";

export const num = (n: number) => n.toLocaleString("en-US");
const machines = (n: number) => `${num(n)} machine${n === 1 ? "" : "s"}`;

/** Warm starts as counts and a share. No share before the first start: 0% would read as a fault. */
export function warmStarts(p: Pick<SandboxPool, "served" | "missed">): { text: string; share?: number } {
  const all = p.served + p.missed;
  if (!all) return { text: "No starts yet" };
  // Rounded down, so that 100% means every one of them.
  return { text: `${num(p.served)} of ${num(all)} start${all === 1 ? " was" : "s were"} warm`, share: Math.floor((p.served / all) * 100) };
}

/** "2 machines wait, 1 GiB of 6.4 GiB". */
export function waitingText(n: PoolNode): string {
  if (!n.waiting) return "No machine waits";
  return `${machines(n.waiting)} wait${n.waiting === 1 ? "s" : ""}, ${gib(n.memoryBytes)}${n.memoryLimit > 0 ? ` of ${gib(n.memoryLimit)}` : ""}`;
}

/** Why fewer machines wait on this one than asked for, in the words after waitingText. */
export function shortWhy(n: PoolNode, p: Pick<SandboxPool, "templates" | "running" | "maxMemoryPercent">): string | undefined {
  if (!n.short) return undefined;
  if (p.maxMemoryPercent === 0) return "sandbox.pool.max_memory is 0";
  if (n.memoryLimit <= 0) return "its memory is not known now";
  const next = Math.min(...p.templates.filter((t) => t.backend === n.backend && t.state === "ready" && t.waiting < p.running).map((t) => t.memoryBytes));
  return n.memoryFree < next ? "too little free memory" : `no room for ${n.waiting ? "more" : "one"}`;
}

/** Why the backend itself does not run on a machine, such as no KVM: nothing can start there, warm or cold. */
export function brokenWhy(list: ComponentInstance[] | undefined, backend: string): string | undefined {
  const c = list?.find((x) => x.id === backend);
  if (!c?.enabled || componentTone(c.state) !== "crashed") return undefined;
  const why = c.fix || c.stateMessage || c.lastError || `Its state is ${componentLabel[c.state]}.`;
  return why.replace(/^[a-z]+ /, (w) => w[0]!.toUpperCase() + w.slice(1)); // the backend writes it to follow a colon
}

/**
 * What `running` machines ready per template would take, counted as the server
 * fills them (core/sandbox/pool.go hold): the template used last first, and on
 * each machine only as many as fit under its limit.
 */
export function poolCost(p: Pick<SandboxPool, "nodes" | "templates">, running: number) {
  const left = new Map(p.nodes.map((n) => [n.backend, n.memoryLimit]));
  const out = { count: 0, bytes: 0, wanted: 0, limit: p.nodes.reduce((sum, n) => sum + n.memoryLimit, 0) };
  for (const t of p.templates) {
    if (t.state === "failed" || t.memoryBytes <= 0) continue;
    const room = left.get(t.backend) ?? 0;
    const n = Math.min(running, Math.floor(Math.max(0, room) / t.memoryBytes));
    left.set(t.backend, room - n * t.memoryBytes);
    out.count += n;
    out.bytes += n * t.memoryBytes;
    out.wanted += running * t.memoryBytes;
  }
  return out;
}

export function costText(p: Pick<SandboxPool, "nodes" | "templates">, running: number): string {
  if (running <= 0) return "Takes no memory: sandboxes start from the snapshots on disk.";
  const c = poolCost(p, running);
  if (!c.wanted) return "Takes no memory yet: there is no template a machine could wait for.";
  if (!c.limit) return "None will wait: how much memory they may take is not known, or sandbox.pool.max_memory is 0.";
  if (!c.count) return "None will wait: each would take more memory than sandbox.pool.max_memory allows.";
  if (c.bytes < c.wanted) return `Up to ${machines(c.count)}, ${gib(c.bytes)}. All would take ${gib(c.wanted)}, and sandbox.pool.max_memory stops at ${gib(c.limit)}${p.nodes.length > 1 ? " on all machines together" : ""}.`;
  return `Up to ${machines(c.count)}, ${gib(c.bytes)} of ${gib(c.limit)}.`;
}

/** A server's clause as the end of a sentence: exactly one full stop. */
const end = (s: string) => `${s.trim().replace(/\.+$/, "")}.`;

/** Why a template is not all it could be, in the order that matters. */
export function templateNotes(t: Template): { tone: "danger" | "warning" | "quiet"; text: string }[] {
  const out: ReturnType<typeof templateNotes> = [];
  if (t.error) out.push({ tone: "danger", text: `${t.state === "ready" ? "The last try to renew it failed" : "It could not be made"}: ${end(t.error)}` });
  if (t.stale) out.push({ tone: "quiet", text: `${t.making ? "A new one is being made" : "It will be made again"}: ${end(t.stale)}${t.state === "ready" ? " This one serves until then." : ""}` });
  if (t.warmupError) out.push({ tone: "warning", text: `Its warm-up command failed, so sandboxes start without what it does: ${end(t.warmupError)}` });
  if (t.lastMiss) out.push({ tone: "quiet", text: `Last cold start: ${end(t.lastMiss)}` });
  return out;
}

export function templateState(t: Template): string {
  if (t.state === "failed") return "Failed";
  if (t.state === "making") return "Being made";
  const have = [t.copies > 0 && `${t.copies} ${t.copies === 1 ? "copy" : "copies"}`, t.waiting > 0 && machines(t.waiting)].filter(Boolean).join(" and ");
  return have ? `${have} ready` : "Ready";
}

/**
 * The way to warm starts from here. undefined: new sandboxes run on microVMs
 * already. switch: a c/microvm instance is there, but sandboxes use another
 * backend. add: there is none, or only one that is off. `used` is what
 * sandboxes run on now (an empty sandbox.backend picks c/gvisor first, then
 * c/microvm, both on the server's own machine, like core/sandbox); undefined:
 * nothing Kild can name.
 */
export function backendWay(list: ComponentInstance[], set: string, warm: string[]): { to?: ComponentInstance; off?: ComponentInstance; used?: string } | undefined {
  const on = list.filter((c) => c.enabled);
  const vm = on.find((c) => c.component === "c/microvm");
  const own = (component: string) => on.find((c) => c.component === component && !c.node);
  const used = set || (own("c/gvisor") ?? own("c/microvm"))?.id;
  if (used && (warm.includes(used) || on.some((c) => c.id === used && c.component === "c/microvm"))) return undefined;
  return { to: vm, off: vm ? undefined : list.find((c) => c.component === "c/microvm"), used };
}
