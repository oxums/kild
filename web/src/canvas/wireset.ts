// Wires are derived, never drawn (D42): from variable references ("vars") and
// from observed traffic ("traffic"). These pure helpers keep the cached view's
// wire list right as either source changes, and tell the canvas which wires
// are arriving (drop in) and leaving (fade out). Tested in wireset.test.ts.
import type { ID, TrafficPair, WireRef, WireSource } from "@/api/types";

export const pairKey = (a: ID, b: ID) => (a < b ? `${a}|${b}` : `${b}|${a}`);
const order = (a: ID, b: ID): [ID, ID] => (a < b ? [a, b] : [b, a]);
const SOURCES: WireSource[] = ["vars", "traffic"];
const sorted = (s: Set<WireSource>) => SOURCES.filter((x) => s.has(x));

function rebuild(byKey: Map<string, WireRef>): WireRef[] {
  return [...byKey.values()].filter((w) => w.sources.length).sort((x, y) => (x.a + x.b < y.a + y.b ? -1 : 1));
}

/**
 * Replaces the traffic side of every wire with `pairs` (a `wires.traffic`
 * event carries the environment's whole set). Variable wires are untouched;
 * a traffic-only wire not in `pairs` has expired and goes away.
 */
export function applyTraffic(wires: readonly WireRef[], pairs: readonly TrafficPair[]): WireRef[] {
  const byKey = new Map<string, WireRef>();
  for (const w of wires) {
    const s = new Set(w.sources);
    s.delete("traffic");
    byKey.set(pairKey(w.a, w.b), { ...w, sources: sorted(s), lastSeen: undefined });
  }
  for (const p of pairs) {
    if (p.a === p.b) continue;
    const k = pairKey(p.a, p.b);
    const [a, b] = order(p.a, p.b);
    const cur = byKey.get(k) ?? { a, b, sources: [] };
    byKey.set(k, { ...cur, sources: sorted(new Set([...cur.sources, "traffic"])), lastSeen: p.lastSeen });
  }
  return rebuild(byKey);
}

/** Sets whether `self` references `other` through variables (a staged variable edit), keeping traffic. */
export function setVarWire(wires: readonly WireRef[], self: ID, other: ID, on: boolean): WireRef[] {
  if (self === other) return [...wires];
  const byKey = new Map(wires.map((w) => [pairKey(w.a, w.b), w]));
  const k = pairKey(self, other);
  const [a, b] = order(self, other);
  const cur = byKey.get(k) ?? { a, b, sources: [] };
  const s = new Set(cur.sources);
  if (on) s.add("vars");
  else s.delete("vars");
  byKey.set(k, { ...cur, sources: sorted(s), refs: on ? cur.refs : undefined });
  return rebuild(byKey);
}

// ---------------------------------------------------------------- what the canvas shows

export interface Shown<T extends { key: string }> {
  item: T;
  /** Left the data: fading out, removed once the fade ends. */
  leaving: boolean;
  /** Arrived after the canvas first drew: drops in with a swing. */
  fresh: boolean;
}

/**
 * The next list to render: every current item (new ones marked fresh unless
 * this is the first draw), plus items that just disappeared, kept at their
 * old place and marked leaving. An item that comes back stops leaving.
 */
export function nextShown<T extends { key: string }>(prev: readonly Shown<T>[], next: readonly T[], first: boolean): Shown<T>[] {
  const had = new Map(prev.map((s) => [s.item.key, s]));
  const now = new Set(next.map((n) => n.key));
  const out: Shown<T>[] = next.map((item) => {
    const p = had.get(item.key);
    return { item, leaving: false, fresh: p ? p.fresh && !p.leaving : !first };
  });
  for (const s of prev) if (!now.has(s.item.key)) out.push(s.leaving ? s : { item: s.item, leaving: true, fresh: false });
  return out;
}

/** Drops a finished leaver. */
export function dropShown<T extends { key: string }>(list: readonly Shown<T>[], key: string): Shown<T>[] {
  return list.filter((s) => !(s.leaving && s.item.key === key));
}

// ---------------------------------------------------------------- why a wire exists

/** "2 min ago", "just now", "3 h ago": compact, like the rest of the canvas. */
export function ago(iso: string | undefined, now = Date.now()): string {
  if (!iso) return "";
  const s = Math.max(0, Math.round((now - Date.parse(iso)) / 1000));
  if (s < 45) return "just now";
  const m = Math.round(s / 60);
  if (m < 60) return `${m} min ago`;
  const h = Math.round(m / 60);
  return h < 48 ? `${h} h ago` : `${Math.round(h / 24)} d ago`;
}

/**
 * What the wire bubble says about why the wire exists: "References REDIS_URL",
 * "References REDIS_URL, PG_URL +1", "Traffic, last 2 min ago", or both joined.
 */
export function wireReason(w: Pick<WireRef, "sources" | "refs" | "lastSeen">, now = Date.now()): string {
  const parts: string[] = [];
  if (w.sources.includes("vars")) {
    const keys = [...new Set((w.refs ?? []).map((r) => r.key))];
    parts.push(keys.length ? `References ${keys.slice(0, 2).join(", ")}${keys.length > 2 ? ` +${keys.length - 2}` : ""}` : "Variable reference");
  }
  if (w.sources.includes("traffic")) parts.push(w.lastSeen ? `Traffic, last ${ago(w.lastSeen, now)}` : "Traffic");
  return parts.join(" · ");
}
