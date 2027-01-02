// Pure helpers of GPUs (D381): what a card is called, how it is, what a service
// asks for, and when something waits for one.
import type { SelectItem } from "@/ui/select";
import type { GpuModel, GpuOptions, GpuValue, GpuView } from "./api";

export const VENDOR: Record<GpuView["vendor"], string> = { nvidia: "NVIDIA", amd: "AMD", intel: "Intel" };
const GIB = 2 ** 30;
/** "24 GB", as makers write it: a card says a little less than what is on its box. */
export const size = (bytes: number | undefined) => (bytes ? `${Math.round(bytes / GIB)} GB` : "");
export const gpus = (n: number) => `${n} ${n === 1 ? "GPU" : "GPUs"}`;

export const asGpu = (v: unknown): GpuValue => (v && typeof v === "object" && !Array.isArray(v) ? (v as GpuValue) : {});
/** How many GPUs each replica of a service asks for. */
export const gpuCount = (config: Record<string, unknown> | undefined) => Math.max(0, Number(asGpu(config?.gpu).count) || 0);

// ---------------------------------------------------------------- one card

export type Look = "free" | "used" | "idle" | "reserved" | "broken" | "out";
/** What it is for who looks at it: in use and not used for a day is its own state, and so is one an admin put aside. */
export const lookOf = (g: GpuView): Look => (g.takenOut && g.state === "broken" ? "out" : g.state === "used" && g.reason && !g.takenOut ? "broken" : g.state === "used" && g.use?.idle ? "idle" : g.state);
export const WORD: Record<Look, string> = { free: "Free", used: "In use", idle: "Not used", reserved: "Reserved", broken: "Not working", out: "Out of use" };

/** Who has it, in a sentence: a service by its name, and "a dev box" for what is none. */
export const holder = (u: NonNullable<GpuView["use"]>) => (u.resourceId ? u.name : u.name.charAt(0).toLowerCase() + u.name.slice(1));

/** "GeForce RTX 4090, 24 GB, in use by Ollama, 63 % busy", for screen readers and tooltips. */
export function describeGpu(g: GpuView): string {
  const look = lookOf(g);
  const who = g.use && (look === "reserved" ? `reserved for ${holder(g.use)}` : `${look === "broken" ? "not working, and given to" : look === "idle" ? "not used by" : "in use by"} ${holder(g.use)}`);
  return [g.model, size(g.memoryBytes), who ?? WORD[look].toLowerCase(), look === "used" && g.use?.percent !== undefined && `${Math.round(g.use.percent)} % busy`].filter(Boolean).join(", ");
}

export interface Counted {
  /** Cards that count for everybody: no parts of cards and no graphics built into a processor, unless there is nothing else. */
  total: number;
  free: number;
  broken: number;
  idle: number;
}
export function count(all: readonly GpuView[]): Counted {
  const whole = all.filter((g) => !g.byName);
  const list = whole.length ? whole : all;
  const n = (l: Look) => list.filter((g) => lookOf(g) === l).length;
  return { total: list.length, free: n("free"), broken: n("broken"), idle: n("idle") };
}
export const freeText = ({ free, total }: Counted) => `${free} of ${total} free`;

// ---------------------------------------------------------------- what a service asks for

const ANY = "any";
/** A model's name is not enough where two differ in memory: core/gpu Fits reads "RTX 4090 24 GB" too. */
const nameOf = (m: GpuModel, all: readonly GpuModel[]) => (m.memoryBytes && all.some((x) => x !== m && x.model === m.model && x.memoryBytes !== m.memoryBytes) ? `${m.model} ${size(m.memoryBytes)}` : m.model);
/** core/gpu plain: a model's name without case, spaces, dashes and the brands at its beginning. */
const BRANDS = new Set(["nvidia", "geforce", "tesla", "quadro", "amd", "radeon", "instinct", "intel", "arc"]);
function plain(model: string): string {
  const w = model.toLowerCase().match(/[a-z0-9]+/g) ?? [];
  while (w.length > 1 && BRANDS.has(w[0]!)) w.shift();
  return w.join("");
}
/** core/gpu Device.Is: "RTX 4090" is a GeForce RTX 4090, and "RTX 4090 24 GB" one with that memory. */
export function isModel(asked: string, m: Pick<GpuModel, "model" | "memoryBytes">): boolean {
  if (plain(asked) === plain(m.model)) return true;
  const x = /^(.*\S)\s+(\d+)\s*(?:GB|GiB|G)$/i.exec(asked);
  return !!x && plain(x[1]!) === plain(m.model) && Math.abs(Number(x[2]) - (m.memoryBytes ?? 0) / GIB) <= Number(x[2]) * 0.08;
}

const takes = (m: GpuModel) => m.free + m.own;
const howMany = (ms: readonly GpuModel[]) => {
  const total = ms.reduce((n, m) => n + m.total, 0);
  const own = ms.reduce((n, m) => n + m.own, 0);
  return `${ms.reduce((n, m) => n + m.free, 0)} of ${total} free${own ? `, it has ${own}` : ""}`;
};

/** The picker: any, of one maker where there are two, and each model with how many are free. Full ones stay: the service waits then. */
export function choices(o: GpuOptions, v: GpuValue): SelectItem<string>[] {
  const common = o.models.filter((m) => !m.byName);
  const makers = [...new Set(common.map((m) => m.vendor))];
  const out: SelectItem<string>[] = [];
  if (common.length || !v.model) out.push({ value: ANY, label: "Any GPU", description: common.length ? howMany(common) : "Every GPU here has to be chosen by name" });
  if (makers.length > 1) for (const k of makers) out.push({ value: `of:${k}`, label: `Any from ${VENDOR[k]}`, description: howMany(common.filter((m) => m.vendor === k)) });
  for (const m of o.models) {
    const full = takes(m) === 0;
    out.push({
      value: `is:${m.vendor}:${nameOf(m, o.models)}`,
      label: m.model,
      description: [size(m.memoryBytes), howMany([m]), m.nodes.join(", ")].filter(Boolean).join(" · "),
      ...(full && { badge: "Full", badgeTone: "warn" as const }),
    });
  }
  const now = pickOf(v, o);
  if (!out.some((i) => i.value === now)) out.push({ value: now, label: v.model || `Any from ${VENDOR[v.vendor as GpuView["vendor"]] ?? v.vendor}`, description: "No machine has it", badge: "Not here", badgeTone: "warn" });
  return out;
}

/** The row of the picker that a service's setting means. */
export function pickOf(v: GpuValue, o: GpuOptions): string {
  if (!v.model) return v.vendor ? `of:${v.vendor}` : ANY;
  const m = o.models.find((x) => (!v.vendor || v.vendor === x.vendor) && isModel(v.model!, x));
  return m ? `is:${m.vendor}:${nameOf(m, o.models)}` : `is:${v.vendor ?? ""}:${v.model}`;
}

/** What is saved for a row: nothing that says nothing. */
export function fromPick(pick: string, count: number): GpuValue {
  const [kind, vendor, ...model] = pick.split(":");
  if (kind === "of") return { count, vendor: vendor as GpuView["vendor"] };
  return kind === "is" ? { count, ...(vendor && { vendor: vendor as GpuView["vendor"] }), model: model.join(":") } : { count };
}

/** What a review says about a change of it (core/api gpuChange). */
export const gpuChange = (v: GpuValue) => (v.count ? `Give each replica ${v.model ? `${v.count} ${v.model}` : `${gpus(v.count)}${v.vendor ? ` (${v.vendor})` : ""}`}` : "Take its GPUs away");

/** What the server says about a choice: the point of it in a line, and the rest for who wants to know. */
export function split(note: string): { line: string; rest: string } {
  const m = /^(.+?)(?:\.\s+|:\s+)(.+)$/s.exec(note);
  return m ? { line: m[1]!, rest: m[2]!.charAt(0).toUpperCase() + m[2]!.slice(1) } : { line: note.replace(/\.$/, ""), rest: "" };
}

// ---------------------------------------------------------------- waiting

// The words of core/placement (short, nowhere) and core/gpu (Short.Brief).
const FOR_GPU = /\bGPUs?\b|needed, and it (?:only )?has /;
/** A reason to wait that is about GPUs. */
export const forGpu = (reason: string | undefined) => FOR_GPU.test(reason ?? "");
/** A deployment that holds at "Deploying" because nobody can give it a GPU now: why, as the server says it. */
export const gpuWait = (state: string | undefined, message: string | undefined) => (state === "deploying" && /\bwaits\b/.test(message ?? "") && forGpu(message) ? message : undefined);
export const WAITS_FOR_GPU = "Waits for a GPU";
