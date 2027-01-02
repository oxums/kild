// Words and amounts of needs. What they mean is decided by core/nodematch.
import { formatBytes, parseBytes } from "@/forms/validate";
import type { Measurement, Need, Needs, NeedType, Wish } from "./api";

export const TYPES: Record<NeedType, string> = { ram: "Memory", cpu: "Processor", gpu: "GPU", disk: "Disk", load: "Load", node: "Node", region: "Region", label: "Label", near: "Runs with", step: "Step" };

export const MEASURES: Record<Measurement, string> = {
  ramFree: "Most free memory",
  swapFree: "Most free swap",
  cpuFree: "Most free processor",
  diskFree: "Most free disk",
  diskIOFree: "Least busy disk",
  networkFree: "Least busy network",
  gpuFree: "Most free GPUs",
  gpuMemoryFree: "Most free GPU memory",
  fewestSteps: "Fewest steps there",
  fastest: "Fastest last time",
};
/** Only something that runs again and again has these. */
export const OF_STEPS: readonly Measurement[] = ["fewestSteps", "fastest"];

export const listOf = (v: string | string[] | null | undefined): string[] => (Array.isArray(v) ? v : v ? [v] : []);
/** As it is saved: a single name needs no list. */
export const namesOf = (v: readonly string[]): string | string[] | undefined => (v.length > 1 ? [...v] : v[0]);

/** A need with names where it has ids. What is unknown stays as it is. */
export function withNames(n: Need, names: ReadonlyMap<string, string>): Need {
  const name = (id: string) => names.get(id) ?? id;
  const all = (v: string | string[] | null | undefined) => namesOf(listOf(v).map(name));
  return tidy({ ...n, ...(n.type === "node" && { is: all(n.is), not: all(n.not) }), ...(n.service && { service: name(n.service) }), ...(n.volume && { volume: name(n.volume) }) }) as Need;
}

export const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

// ---------------------------------------------------------------- amounts

export type Bound = "min" | "max" | "range";
export interface Bounds {
  op: Bound;
  a: string;
  b: string;
}
/** "5gb+", "5gb-", "5gb..20gb"; without a sign it means at least. */
export function boundsOf(v: string | number): Bounds {
  const s = String(v).trim();
  const [from, to] = s.split("..");
  if (to !== undefined) return { op: "range", a: from!.trim(), b: to.trim() };
  if (s.endsWith("-")) return { op: "max", a: s.slice(0, -1).trim(), b: "" };
  return { op: "min", a: s.replace(/\+$/, "").trim(), b: "" };
}
export const amountOf = ({ op, a, b }: Bounds) => (op === "range" ? `${a}..${b || a}` : op === "max" ? `${a}-` : `${a}+`);

/** What was typed as it is saved; undefined: no such amount. */
export type Read = (text: string) => string | undefined;
/** A size. A number alone means GB, which is what machines are counted in. */
export const readSize: Read = (t) => {
  const n = parseBytes(/^\s*[\d.]+\s*$/.test(t) ? `${t.trim()}gb` : t);
  return n ? formatBytes(n) : undefined;
};
export const readCount: Read = (t) => (/^\s*(\d+\.?\d*|\.\d+)\s*$/.test(t) && Number(t) > 0 ? String(Number(t)) : undefined);
export const readPercent: Read = (t) => {
  const n = Number(t.trim().replace(/\s*%$/, "") || NaN);
  return n > 0 && n <= 100 ? `${n}%` : undefined;
};

// ---------------------------------------------------------------- rows

/** What keeps a row the same row while its entry changes, moves, or is replaced from outside. */
export interface Row<T> {
  id: number;
  v: T;
}
let last = 0;
export function keyed<T>(list: readonly T[], was: readonly Row<T>[] = []): Row<T>[] {
  const free = [...was];
  const out = list.map((v) => {
    const i = free.findIndex((r) => same(r.v, v));
    return i < 0 ? undefined : free.splice(i, 1)[0];
  });
  return list.map((v, i) => {
    if (out[i]) return out[i];
    const here = was[i] && free.includes(was[i]) ? was[i] : undefined; // changed in its place
    return { id: here?.id ?? ++last, v };
  });
}

const amount = (v: string | number | undefined, unit = "") => {
  if (v === undefined || v === "") return "";
  const { op, a, b } = boundsOf(v);
  return op === "range" ? `${a} to ${b}${unit}` : `${op === "max" ? "at most" : "at least"} ${a}${unit}`;
};
const either = (n: Need) => [listOf(n.is).join(" or "), listOf(n.not).length ? `not ${listOf(n.not).join(" or ")}` : ""].filter(Boolean).join(", ");

/** One row in words, for screen readers. */
export function wordsOf(w: Wish): string {
  if (typeof w === "string") return MEASURES[w] ?? w;
  const what = TYPES[w.type] ?? w.type;
  switch (w.type) {
    case "ram":
      return `${what} ${amount(w.amount)} ${w.of === "total" ? "in all" : "free"}${w.includeSwap ? ", with swap" : ""}`;
    case "cpu":
      return [what, w.cores !== undefined && `${amount(w.cores)} cores ${w.of === "total" ? "in all" : "free"}`, w.arch].filter(Boolean).join(" ");
    case "gpu":
      return [String(w.count ?? 1), w.status === "any" ? "" : "free", w.model ?? what, w.memory && `with ${amount(w.memory)}`].filter(Boolean).join(" ");
    case "disk":
      return [what, w.free !== undefined && `${amount(w.free)} free`, w.volume && `in ${w.volume}`, w.kind?.toUpperCase()].filter(Boolean).join(" ");
    case "load":
      return `Processor less than ${w.below} busy`;
    case "near":
      return `Where ${w.service} runs`;
    case "step":
      return w.same ? `Where the step ${w.same} ran` : `Not where the step ${listOf(w.not).join(" or ")} ran`;
    default:
      return `${what} ${either(w)}`;
  }
}

/** Nothing empty is saved. */
export function tidy<T extends object>(v: T): T | undefined {
  const out = Object.fromEntries(Object.entries(v).filter(([, x]) => x !== undefined && x !== "" && x !== false && !(Array.isArray(x) && !x.length) && !(x && typeof x === "object" && !Object.keys(x).length)));
  return Object.keys(out).length ? (out as T) : undefined;
}

/** The same question for a terminal. */
export function commandOf({ required = [], prefers = [], preferOptions: p = {} }: Needs): string {
  const quoted = (s: string) => `'${s.replaceAll("'", `'\\''`)}'`;
  const each = (flag: string, list: readonly Wish[]) => list.map((w) => `--${flag} ${typeof w === "string" ? w : quoted(JSON.stringify(w))}`);
  return ["kild nodes match", ...each("required", required), ...each("prefers", prefers), p.default && `--default ${p.default}`, p.resourcesFreeType && `--compare ${p.resourcesFreeType}`, p.significant && `--significant ${p.significant}`].filter(Boolean).join(" ");
}
