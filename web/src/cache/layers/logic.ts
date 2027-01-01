// What the layer screens (D395) work out themselves: tiles, bubbles, times and
// the words of rules. No React, tested in logic.test.ts.
import { bytes } from "@/lib/format";
import type { NodeImages } from "../types";
import type { Kind, Layer, LayerGroup, LayerMap, Rule, RulesDraft, Shown, ShownGroup, ShownKind } from "./types";

export const KINDS: Kind[] = ["base", "system", "deps", "folder", "app", "source"];

export const KIND_LABEL: Record<ShownKind, string> = {
  base: "Base images",
  system: "System packages",
  deps: "Dependencies",
  folder: "Build folders",
  app: "App layers",
  source: "Source copies",
  own: "BuildKit's own",
  image: "Pulled images",
};

/** The tokens the metrics use too: one hue per kind, tuned per theme. */
export const KIND_COLOR: Record<ShownKind, string> = {
  base: "var(--color-cpu)",
  system: "var(--color-disk-read)",
  deps: "var(--color-ram)",
  folder: "var(--color-net-out)",
  app: "var(--color-disk-write)",
  source: "var(--color-net-in)",
  own: "var(--color-fg-subtle)",
  image: "var(--color-live)",
};

export const H = 3_600_000;
export const GIB = 2 ** 30;

export const layerKey = (l: Pick<Layer, "cache" | "id">) => `${l.cache}/${l.id}`;

// ---------------------------------------------------------------- times

/** 1440 → "60 days", 12 → "12 hours". */
export function hoursText(h: number): string {
  if (h < 48 && h % 24) return h === 1 ? "1 hour" : `${h} hours`;
  const d = Math.round(h / 24);
  return d === 1 ? "1 day" : `${d} days`;
}

/** "1d,12h" → [12, 24]: hours, sorted, without what cannot be read. */
export function parseTimes(s: string): number[] {
  const out = s
    .split(",")
    .map((x) => /^\s*(\d+(?:\.\d+)?)\s*([hd])\s*$/i.exec(x))
    .filter((m) => m !== null)
    .map((m) => Math.round(Number(m[1]) * (m[2]!.toLowerCase() === "d" ? 24 : 1)))
    .filter((h) => h > 0);
  return [...new Set(out)].sort((a, b) => a - b);
}

/** "1, 5" → bytes, sorted. */
export const parseSizes = (s: string): number[] =>
  [...new Set(s.split(",").map((x) => Number.parseFloat(x)))]
    .filter((n) => n > 0)
    .sort((a, b) => a - b)
    .map((n) => Math.round(n * GIB));

/** When a layer goes if nothing uses it. */
export function goesText(l: Pick<Layer, "busy" | "never" | "goesAt">, now = Date.now()): string {
  if (l.busy) return "A build uses it";
  if (l.never) return "Never";
  if (!l.goesAt) return "When space is needed";
  const h = (Date.parse(l.goesAt) - now) / H;
  if (h <= 0) return "At the next clean-up";
  return h < 1 ? "Within the hour" : `In ${hoursText(h < 48 ? Math.round(h) : Math.round(h / 24) * 24)}`;
}

/** "1 layer stays", "3 layers stay". */
export const staysText = (n: number) => `${n} ${n === 1 ? "layer stays" : "layers stay"}`;

/** "web, admin and 2 previews"; others' projects are only counted by the server's flag. */
export function usersText(l: Pick<Layer, "users" | "others">): string {
  const names = new Set<string>();
  const ignored = new Set(l.users.filter((u) => u.ignored && !u.preview).map((u) => u.service));
  for (const u of l.users) if (!u.ignored) ignored.delete(u.service);
  const previews = new Set<string>();
  for (const u of l.users) (u.preview ? previews : names).add(u.preview ? u.environmentId : u.service);
  const all = [...names].map((n) => (ignored.has(n) ? `${n} (ignores it now)` : n));
  const out = all.slice(0, 3);
  if (all.length > 3) out.push(`${all.length - 3} more`);
  if (previews.size) out.push(`${previews.size} ${previews.size === 1 ? "preview" : "previews"}`);
  if (l.others) out.push("projects you can't see");
  return out.join(", ") || "Not known";
}

/** The newest deployment that used it and that this person can open. */
export const lastBuild = (l: Pick<Layer, "users">) => l.users.find((u) => u.deploymentId && u.environmentId);

/** A label that breaks after slashes too, and never between the dashes of a flag and its name. For the eye only. */
export const tight = (s: string) => s.replace(/(^|\s)-+/g, (m) => m.replace(/-/g, "\u2011")).replace(/\/(?=.)/g, "/\u200b");

/** What a bubble of `r` px can say on its two lines, "" when not even that fits. */
export function bubbleText(label: string, r: number): string[] {
  const [a = "", b = ""] = label.includes(" ") ? label.split(" ") : label.split(/(?<=\/)/);
  const fits = (s: string) => s.length * 6 <= 2 * r - 8;
  return !fits(a) ? [] : b && fits(b) ? [a, b] : [a];
}

// ---------------------------------------------------------------- tiles

export interface Rect {
  x: number;
  y: number;
  w: number;
  h: number;
}

/**
 * Squarified treemap (Bruls, Huizing, van Wijk 2000): areas follow `sizes`,
 * which have to be sorted, the largest first; a row is closed when another
 * item would make its worst side ratio worse.
 */
export function squarify(sizes: number[], box: Rect): Rect[] {
  const total = sizes.reduce((a, b) => a + b, 0);
  const out: Rect[] = [];
  if (total <= 0 || box.w <= 0 || box.h <= 0) return sizes.map(() => ({ ...box, w: 0, h: 0 }));
  const scale = (box.w * box.h) / total;
  let { x, y, w, h } = box;
  let i = 0;
  while (i < sizes.length) {
    const side = Math.min(w, h);
    let sum = 0;
    let n = 0;
    let worst = Infinity;
    while (i + n < sizes.length) {
      const next = sum + sizes[i + n]! * scale;
      // The first of a row is its largest and the last its smallest.
      const ratio = Math.max((side * side * sizes[i]! * scale) / (next * next), (next * next) / (side * side * sizes[i + n]! * scale));
      if (n && !(ratio <= worst)) break;
      worst = ratio;
      sum = next;
      n++;
    }
    const thick = side > 0 ? Math.min(sum / side, w >= h ? w : h) : 0;
    let at = 0;
    for (const s of sizes.slice(i, i + n)) {
      const len = thick > 0 ? (s * scale) / thick : 0;
      out.push(w >= h ? { x, y: y + at, w: thick, h: len } : { x: x + at, y, w: len, h: thick });
      at += len;
    }
    if (w >= h) [x, w] = [x + thick, w - thick];
    else [y, h] = [y + thick, h - thick];
    i += n;
  }
  return out;
}

export interface Tile extends Rect {
  key: string;
  /** Without one: the small layers of the group, added up. */
  layer?: Shown;
  bytes: number;
  layers: number;
}
export interface TileGroup extends Rect {
  group: ShownGroup;
  tiles: Tile[];
}

const inset = (r: Rect, by: number): Rect => ({ x: r.x + by, y: r.y + by, w: Math.max(0, r.w - 2 * by), h: Math.max(0, r.h - 2 * by) });

/** The group of the map that holds pulled images. */
export const IMAGES = "images";

/** "postgres:17" for docker.io/library/postgres:17. */
export const shortRef = (ref: string) => ref.replace(/^docker\.io\/(library\/)?/, "");

/** A machine's pulled images as one more group of the map. */
export const imageGroup = (v: NodeImages): ShownGroup => ({
  id: IMAGES,
  name: KIND_LABEL.image,
  bytes: v.totalBytes,
  layers: v.images.length,
  mayDelete: false,
  rest: [],
  top: v.images.map((im) => ({ kind: "image", image: im, cache: IMAGES, id: `${im.namespace ?? ""}|${im.ref}`, label: shortRef(im.ref), step: "", command: im.ref, bytes: im.sizeBytes, createdAt: im.createdAt ?? "", usedAt: im.createdAt ?? "", users: [], mayDelete: false, mayKeep: false })),
});

/** Lays the map out in w x h. Tiles under `min` px are put into the group's "small layers". */
export function layoutMap(groups: ShownGroup[], w: number, h: number, min: number, head = 30, gap = 3): TileGroup[] {
  const shown = groups.filter((g) => g.bytes > 0).sort((a, b) => b.bytes - a.bytes);
  const total = shown.reduce((n, g) => n + g.bytes, 0);
  // A project of a few megabytes stays large enough to be seen and clicked.
  const sizes = shown.map((g) => Math.max(g.bytes, total * 0.012));
  const order = shown.map((_, i) => i).sort((a, b) => sizes[b]! - sizes[a]!);
  const rects = squarify(order.map((i) => sizes[i]!), { x: 0, y: 0, w, h });
  return order.map((gi, at) => {
    const group = shown[gi]!;
    const box = inset(rects[at]!, gap);
    const area = { x: 6, y: head, w: Math.max(0, box.w - 12), h: Math.max(0, box.h - head - 6) };
    const layers = group.top.filter((l) => l.bytes > 0);
    let n = layers.length;
    for (;;) {
      const big = layers.slice(0, n);
      const rest = group.bytes - big.reduce((a, l) => a + l.bytes, 0);
      const items: { layer?: Shown; bytes: number }[] = big.map((layer) => ({ layer, bytes: layer.bytes }));
      if (rest > 0) {
        const i = items.findIndex((x) => x.bytes < rest);
        items.splice(i < 0 ? items.length : i, 0, { bytes: rest });
      }
      const rs = squarify(items.map((i) => i.bytes), area);
      const small = big.length && rs.some((r, i) => items[i]!.layer && Math.min(r.w, r.h) - gap < min);
      if (small && n > 1) {
        n = Math.max(1, Math.min(n - 1, Math.floor(n * 0.8)));
        continue;
      }
      const tiles = rs.map((r, i): Tile => {
        const it = items[i]!;
        const t = inset(r, gap / 2);
        return { ...t, key: it.layer ? layerKey(it.layer) : `rest/${group.id}`, layer: it.layer, bytes: it.bytes, layers: it.layer ? 1 : group.layers - big.length };
      });
      return { ...box, group, tiles };
    }
  });
}

export type Arrow = "ArrowLeft" | "ArrowRight" | "ArrowUp" | "ArrowDown";

/** The nearest rectangle in the arrow's direction, straight ahead before sideways. */
export function nextTile(rects: (Rect & { key: string })[], from: string, dir: Arrow): string | undefined {
  const at = rects.find((r) => r.key === from);
  if (!at) return rects[0]?.key;
  const across = dir === "ArrowLeft" || dir === "ArrowRight";
  const sign = dir === "ArrowRight" || dir === "ArrowDown" ? 1 : -1;
  const mid = (r: Rect) => (across ? [r.x + r.w / 2, r.y + r.h / 2] : [r.y + r.h / 2, r.x + r.w / 2]) as [number, number];
  const [a, b] = mid(at);
  let best: { key: string; d: number } | undefined;
  for (const r of rects) {
    if (r.key === from) continue;
    const [c, e] = mid(r);
    const ahead = (c - a) * sign;
    if (ahead <= 1) continue;
    const overlap = across ? Math.min(at.y + at.h, r.y + r.h) - Math.max(at.y, r.y) : Math.min(at.x + at.w, r.x + r.w) - Math.max(at.x, r.x);
    const d = ahead + (overlap > 0 ? 0 : 3 * Math.abs(e - b));
    if (!best || d < best.d) best = { key: r.key, d };
  }
  return best?.key;
}

// ---------------------------------------------------------------- the time line

/** Hours unused → 0..1. The square root gives the last days, where most is, the room. */
export const timeX = (hours: number, days: number) => Math.sqrt(Math.min(1, Math.max(0, hours) / (days * 24)));
/** 0..1 → whole days. */
export const xDays = (x: number, days: number) => Math.round(Math.min(1, Math.max(0, x)) ** 2 * days);

const TICKS: [number, string][] = [
  [0, "now"],
  [1, "1 day"],
  [3, "3 days"],
  [7, "1 week"],
  [14, "2 weeks"],
  [30, "1 month"],
  [60, "2 months"],
  [120, "4 months"],
  [240, "8 months"],
  [365, "1 year"],
];
/** Labels that fit `width` px without touching. */
export function ticks(days: number, width: number, min = 62): { x: number; label: string }[] {
  const out: { x: number; label: string }[] = [];
  for (const [d, label] of TICKS) {
    if (d > days) break;
    const x = timeX(d * 24, days);
    if (!out.length || (x - out.at(-1)!.x) * width >= min) out.push({ x, label });
  }
  return out;
}

export interface Bubble {
  key: string;
  x: number;
  y: number;
  r: number;
  layer?: Layer;
  hours: number;
  /** When it was last used. */
  at: string;
  bytes: number;
  layers: number;
}

/**
 * One row of bubbles (a bee swarm): each stands at its time and is moved up,
 * down or a little aside until it touches no other. What finds no room joins
 * the nearest bubble of small layers.
 */
export function swarm(g: LayerGroup, now: number, days: number, w: number, h: number, unit: number, minR = 5): Bubble[] {
  const maxR = h / 2 - 3;
  const items = [
    ...g.top.map((l) => ({ key: layerKey(l), layer: l as Layer | undefined, at: l.usedAt, bytes: l.bytes, layers: 1 })),
    ...g.rest.map((r, i) => ({ key: `rest/${g.id}/${i}`, layer: undefined as Layer | undefined, at: r.usedAt, bytes: r.bytes, layers: r.layers })),
  ].sort((a, b) => b.bytes - a.bytes);
  const out: Bubble[] = [];
  const lost: Bubble[] = [];
  for (const it of items) {
    const hours = Math.max(0, (now - Date.parse(it.at)) / H);
    const r = Math.min(maxR, Math.max(minR, Math.sqrt(it.bytes) * unit));
    const x0 = Math.min(w - r, Math.max(r, timeX(hours, days) * w));
    const b: Bubble = { key: it.key, layer: it.layer, bytes: it.bytes, layers: it.layers, hours, at: it.at, r, x: x0, y: h / 2 };
    const free = (x: number, y: number) => out.every((o) => (o.x - x) ** 2 + (o.y - y) ** 2 >= (o.r + r + 1.5) ** 2);
    const spot = () => {
      for (let dx = 0; dx <= Math.max(48, maxR * 2.5); dx += 4)
        for (const sx of dx ? [dx, -dx] : [0])
          for (let dy = 0; dy <= h / 2 - r; dy += 4)
            for (const sy of dy ? [dy, -dy] : [0]) {
              const x = x0 + sx;
              if (x >= r && x <= w - r && free(x, h / 2 + sy)) return { x, y: h / 2 + sy };
            }
    };
    const s = spot();
    if (s) out.push(Object.assign(b, s));
    else lost.push(b);
  }
  for (const b of lost) {
    const near = out.filter((o) => !o.layer).sort((p, q) => Math.abs(p.x - b.x) - Math.abs(q.x - b.x))[0] ?? out.reduce<Bubble | undefined>((p, q) => (!p || q.r < p.r ? q : p), undefined);
    if (!near) continue;
    near.bytes += b.bytes;
    near.layers += b.layers;
    near.layer = undefined;
    if (b.hours < near.hours) [near.hours, near.at] = [b.hours, b.at]; // it goes when its youngest does
  }
  return out;
}

/** Bytes → radius factor, so that the largest bubble of all fills its row. */
export function bubbleUnit(m: Pick<LayerMap, "groups">, h: number): number {
  let most = 0;
  for (const g of m.groups) {
    for (const l of g.top) most = Math.max(most, l.bytes);
    for (const r of g.rest) most = Math.max(most, r.bytes);
  }
  return most ? (h / 2 - 3) / Math.sqrt(most) : 0;
}

/** Hours a layer of this kind is kept in a clean-up; -1: kept whatever its age. */
export const keptHours = (kind: Kind | undefined, line: number, kinds: Partial<Record<Kind, number>>) => (kind && kinds[kind] !== undefined ? kinds[kind] : line);

/** What a clean-up would free as far as the page knows; the server's preview, which knows rules and what stands on what, follows. */
export function estimate(m: LayerMap, line: number, kinds: Partial<Record<Kind, number>>, now: number): { bytes: number; layers: number } {
  let b = 0;
  let n = 0;
  for (const g of m.groups) {
    if (g.id === "other" && !m.admin) continue;
    for (const l of g.top) {
      const keep = keptHours(l.kind, line, kinds);
      if (keep >= 0 && !l.never && !l.busy && now - Date.parse(l.usedAt) >= keep * H) [b, n] = [b + l.bytes, n + 1];
    }
    for (const r of g.rest) if (now - Date.parse(r.usedAt) >= line * H) [b, n] = [b + r.bytes, n + r.layers];
  }
  return { bytes: b, layers: n };
}

// ---------------------------------------------------------------- tanks

/** A round size above `n`: 1, 2, 5, 10, 20, 50… GiB. */
export function niceSize(n: number): number {
  let s = GIB;
  for (let i = 0; s < n; i++) s = [1, 2, 5][(i + 1) % 3]! * 10 ** Math.floor((i + 1) / 3) * GIB;
  return s;
}

/** What a tank holds at its top: room above both the content and the limit. */
export const tankScale = (used: number, limit: number) => niceSize(Math.max(used, limit) * 1.25);

/** Where a drag lets go, 0 (empty) to 1 (top): a round size, or 0 for no limit near the top. */
export function tankLimit(f: number, scale: number): number {
  if (f >= 0.97) return 0;
  const step = scale >= 20 * GIB ? GIB : scale >= 5 * GIB ? GIB / 2 : GIB / 10;
  return Math.max(step, Math.round((f * scale) / step) * step);
}

// ---------------------------------------------------------------- rules

/** A rule as a sentence, for screen readers, menus and toasts. */
export function ruleText(r: Rule, name: (projectId: string, serviceId?: string) => string): string {
  const what = r.step ? `“${r.step}”` : r.kind ? KIND_LABEL[r.kind].toLowerCase() : "every layer";
  const who = [r.service ? name(r.project ?? "", r.service) : r.project ? name(r.project) : "", r.previews ? "preview branches" : ""].filter(Boolean).join(", ");
  const of = who ? ` of ${who}` : "";
  if (r.never) return `Never delete ${what}${of}`;
  const time = r.hours ? ` for ${hoursText(r.hours)} after the last use` : "";
  const size = r.maxBytes ? `${time ? "," : ""} up to ${bytes(r.maxBytes)}${r.perProject ? " per project" : ""}` : "";
  return `Keep ${what}${of}${time}${size}`;
}

/** Moves item `from` to `to`. */
export function move<T>(list: T[], from: number, to: number): T[] {
  const out = [...list];
  const [x] = out.splice(from, 1);
  if (x === undefined) return list;
  out.splice(Math.max(0, Math.min(out.length, to)), 0, x);
  return out;
}

const whole = (r: Rule) => !r.step && !r.project && !r.service && !r.previews;

/**
 * The rules a clean-up becomes with "Do this every day": one per kind that has
 * its own time, instead of the last clean-up's. They stand before the first
 * rule for a whole kind, which would hide them, and after those for one
 * project, service or step.
 */
export function dailyRules(rules: Rule[], kinds: Partial<Record<Kind, number>>): Rule[] {
  const own = (Object.entries(kinds) as [Kind, number][]).map(([kind, h]): Rule => ({ id: `daily-${kind}`, kind, ...(h < 0 ? { never: true } : { hours: Math.max(1, h) }) }));
  const out = rules.filter((r) => !r.id.startsWith("daily-"));
  const at = out.findIndex(whole);
  out.splice(at < 0 ? out.length : at, 0, ...own);
  return out;
}

/** Whether a rule before the i-th fits everything the i-th does, so that it never counts. */
export function covered(rules: Rule[], i: number): boolean {
  const r = rules[i]!;
  // A pin holds one layer of its step only; the others go on to the next rule.
  return rules.slice(0, i).some((b) => !(b.never && b.step) && (["kind", "step", "project", "service", "previews"] as const).every((k) => !b[k] || b[k] === r[k]));
}

const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

/**
 * A draft on top of what is saved now, which is not always what it began from:
 * only what the person changed counts. Rules others added stand in front (a
 * new pin does), and those they deleted go unless they were changed here.
 */
export function rebase(from: RulesDraft, draft: RulesDraft, now: RulesDraft): RulesDraft {
  if (same(from, now)) return draft;
  const by = (rs: Rule[]) => new Map(rs.map((r) => [r.id, r]));
  const [was, is] = [by(from.rules), by(now.rules)];
  const limits = { ...now.limits };
  for (const k of new Set([...Object.keys(from.limits), ...Object.keys(draft.limits)])) {
    if (from.limits[k] === draft.limits[k]) continue;
    if (draft.limits[k]) limits[k] = draft.limits[k];
    else delete limits[k];
  }
  return {
    rules: same(from.rules, draft.rules) ? now.rules : [...now.rules.filter((r) => !was.has(r.id) && !draft.rules.some((d) => d.id === r.id)), ...draft.rules.map((r) => (same(r, was.get(r.id)) ? is.get(r.id) : r)).filter((r) => r !== undefined)],
    limits,
    maxAgeMs: from.maxAgeMs === draft.maxAgeMs ? now.maxAgeMs : draft.maxAgeMs,
    maxBytes: from.maxBytes === draft.maxBytes ? now.maxBytes : draft.maxBytes,
    imagesMaxBytes: from.imagesMaxBytes === draft.imagesMaxBytes ? now.imagesMaxBytes : draft.imagesMaxBytes,
  };
}

/** Slabs of the stack: the square root keeps a small one readable beside a large one. */
export const slabWidth = (b: number, most: number) => (most > 0 && b > 0 ? 0.42 + 0.58 * Math.sqrt(b / most) : 0.42);
