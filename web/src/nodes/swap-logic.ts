// The words of swap (D408, D409): what a machine's swap is made of, what each
// choice for it means there, and what "Automatic" is for a service.
import { bytes } from "@/lib/format";
import { parseBytes } from "@/forms/validate";
import type { SwapArea, SwapFileView, SwapState } from "./api";
import type { SwapHere } from "./placement-api";

export type SwapBy = SwapState["managedBy"];

export const DEVICES: Record<NonNullable<SwapArea["device"]>, string> = { nvme: "NVMe", ssd: "SSD", hdd: "Hard disk", card: "Memory card", network: "Network disk", virtual: "Virtual disk", memory: "zram" };
export const deviceOf = (a: SwapArea) => (a.device ? DEVICES[a.device] : a.zfs ? "ZFS" : a.kind === "file" ? "File" : "Partition");
export const SPEEDS: Record<SwapArea["speed"], { word: string; text: string }> = {
  fast: { word: "Fast", text: "Memory comes back from it quickly" },
  slow: { word: "Slow", text: "Memory comes back from it slowly, so services get less of it" },
  memory: { word: "In memory", text: "Compressed, so it takes some memory itself and does not count as room" },
};

/** It is on its way: the machine is asked more often. */
export const swapFileBusy = (f: SwapFileView | undefined) => f?.state === "adding" || f?.state === "removing" || f?.state === "keeping";
/** The size a swap file is to have, undefined while the field holds none that fits. */
export const swapSize = (f: SwapFileView, v: unknown) => (typeof v === "number" && v >= (f.leastBytes ?? 0) && v <= (f.mostBytes ?? 0) ? v : undefined);

/** What to know about the swap that is there, worst first. */
export function warnings(s: SwapState): string[] {
  return [
    s.areas.some((a) => a.zfs) && "It is on ZFS, where the machine can lock up when memory is short. Use a partition of its own.",
    s.areas.some((a) => !a.encrypted && a.speed !== "memory") && "It is not encrypted: what services keep in memory, passwords too, can end up on that disk in clear text.",
    s.swappiness === 0 && "The kernel uses it only in an emergency (vm.swappiness is 0). To change that: sudo sysctl vm.swappiness=60",
    s.container === "lxc" && "This machine is a container: the host around it decides how much swap it has.",
  ].filter((x) => typeof x === "string");
}

const services = (n: number) => `${n} ${n === 1 ? "service" : "services"}`;
/** "Web app, API and 3 more". */
const names = (all: readonly { name: string }[]) => {
  const list = all.length > 3 ? [...all.slice(0, 2).map((x) => x.name), `${all.length - 2} more`] : all.map((x) => x.name);
  return list.length > 1 ? `${list.slice(0, -1).join(", ")} and ${list.at(-1)}` : (list[0] ?? "");
};

/** What a choice means on this machine, with its numbers. */
export function means(s: SwapState, by: SwapBy): string[] {
  const own = s.services.filter((x) => x.setting !== "auto");
  const later = s.services.filter((x) => x.later);
  const wait = later.length > 0 && `${names(later)}: ${later[0]!.later!.charAt(0).toLowerCase()}${later[0]!.later!.slice(1)}.`;
  if (by === "system")
    return [
      `Kild counts memory only, so it may put services to sleep while ${s.freeBytes > 0 ? `${bytes(s.freeBytes)} of swap is` : "swap is"} free.`,
      s.services.length > own.length && `${own.length ? "The other services" : "Services"} may use any amount.${own.length ? ` ${names(own)} ${own.length === 1 ? "keeps its own limit" : "keep their own limits"}.` : ""}`,
      wait,
    ].filter((x) => typeof x === "string");
  const limited = s.services.filter((x) => !(x.paused && x.limitBytes === -1)); // the line about the paused ones says the rest
  const some = limited.filter((x) => x.shareBytes > 0);
  const over = s.managedBy === "kild" ? s.services.filter((x) => x.over) : [];
  return [
    s.countsPercent > 0 ? `${s.countsPercent}% of what is free counts as room, so fewer services are put to sleep.` : "It does not count as room, since it takes memory itself.",
    limited.length > 0 && (some.length ? `${services(some.length)} may use up to ${bytes(s.sharedOutBytes)}${some.length > 1 ? " together" : ""}${some.length < limited.length ? `, ${limited.length - some.length} none` : ""}.` : "No service that runs here gets any: critical ones, databases and queues do not."),
    s.managedBy === "kild" && s.pausedMemory && `Paused services: ${movedOut(s)}.${s.pausedMemory.why ? ` ${s.pausedMemory.why}.` : ""}`,
    over.length > 0 && `${names(over)} ${over.length === 1 ? "has" : "have"} more there than allowed. It comes back as it is used.`,
    wait,
  ].filter((x) => typeof x === "string");
}

/** What the paused services of a machine moved out (D467), undefined when none is paused there. */
export function movedOut(s: SwapState | undefined): string | undefined {
  const p = s?.pausedMemory;
  return p && [p.swapBytes > 0 && `${bytes(p.swapBytes)} moved out`, (p.memoryBytes >= 2 ** 20 || !p.swapBytes) && `${bytes(p.memoryBytes)} in memory`].filter(Boolean).join(", ");
}

/** Where a paused service's memory is, as its state says on hover. "" when nobody knows. */
export function whereMemory(on: readonly SwapHere[] | undefined): string {
  const paused = on?.filter((m) => m.paused) ?? [];
  const out = paused.reduce((n, m) => n + (m.usedBytes ?? 0), 0);
  const held = paused.reduce((n, m) => n + m.memoryBytes, 0);
  if (out < 2 ** 20) return held < 2 ** 20 ? "" : `It holds ${bytes(held)} of memory, so it goes on at once.`;
  return `${bytes(out)} of its memory ${held < 2 ** 20 ? "is in swap" : `is in swap, ${bytes(held)} in memory`}, so its first answer takes a moment.`;
}

/** A replica's limit: "none", "any amount" or a size. */
export const limitText = (n: number | undefined) => (n === undefined ? "not known" : n < 0 ? "any amount" : n === 0 ? "none" : bytes(n));

/** For the server 1gb is 10^9 bytes and 1gib is 2^30, which is what every size on this page means by gb. */
export const toSwap = (text: string) => text.trim().replace(/^([\d.]+\s*[kmgt])b?$/i, "$1ib");
export const shownSwap = (v: unknown) => {
  const s = typeof v === "string" ? v.trim().toLowerCase() : "";
  const ten = /^([\d.]+)\s*([kmgt])b$/.exec(s); // somebody wrote it in a project file
  return ten ? bytes(Number(ten[1]) * 1000 ** ("kmgt".indexOf(ten[2]!) + 1)) : s.replace(/ib$/, "b");
};

export type SwapMode = "auto" | "off" | "upto";
export const swapMode = (v: unknown): SwapMode => {
  const s = typeof v === "string" ? v.trim().toLowerCase() : "";
  return s === "" || s === "auto" ? "auto" : s === "off" ? "off" : "upto";
};

/** What the choice of a service comes to where it runs now; undefined: nothing is known yet. */
export function swapNote(on: readonly SwapHere[] | undefined, mode: SwapMode, amount?: unknown): string | undefined {
  if (!on?.length || mode === "off") return;
  const where = (l: readonly SwapHere[]) => names(l.map((m) => ({ name: m.node === "server" ? "the server" : m.node })));
  const bad = on.find((m) => m.problem);
  if (bad) return `${bad.problem}.`;
  const known = on.filter((m) => m.totalBytes !== undefined); // the others were not looked at yet
  if (!known.length) return;
  if (known.every((m) => m.totalBytes === 0)) return `No swap on ${where(known)}, so this changes nothing yet.`;
  if (mode === "upto") {
    const n = parseBytes(String(amount ?? ""));
    const less = known.filter((m) => m.totalBytes! > 0 && n !== null && n > m.totalBytes!);
    return less.length ? `More than there is on ${where(less)}: ${bytes(Math.min(...less.map((m) => m.totalBytes!)))}.` : undefined;
  }
  const by = new Map<string, SwapHere[]>();
  for (const m of known) by.set(m.autoBytes === undefined ? "not known" : limitText(m.autoBytes), [...(by.get(limitText(m.autoBytes)) ?? []), m]);
  return `Now ${[...by].map(([most, l]) => (by.size > 1 || known.length > 1 ? `${most} on ${where(l)}` : most)).join(", ")}${known.some((m) => (m.autoBytes ?? 0) > 0) ? " for each replica" : ""}.`;
}
