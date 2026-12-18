// Group order for the command palette. cmdk 1.1.1 sorts items inside a group, but its group
// re-sort never applies (it looks groups up by id while their data-value is the heading). So
// groups keep render order, and Enter runs the first enabled match of the earliest group: a
// weak keyword hit in "Navigate" beat an exact "Duplicate …" further down. Order them here.
import { defaultFilter } from "cmdk";

export interface Rankable {
  value: string;
  keywords?: string[];
  disabled: boolean;
}

export interface Findable {
  title: string;
  key: string;
  description?: string;
}

/**
 * The best `limit` settings for `query`, best first. Fuzzy on the short title and key
 * only; the description counts as a plain substring hit. Scoring ~500 long
 * "title key description" strings with cmdk on every keystroke, and mounting them
 * all, was what made the palette lag.
 */
export function topSettings<D extends Findable>(defs: readonly D[], query: string, limit: number, score = defaultFilter): D[] {
  const q = query.trim().toLowerCase();
  if (q.length < 2 || limit <= 0) return [];
  const hits: { d: D; s: number }[] = [];
  for (const d of defs) {
    let s = score(`${d.title} ${d.key}`, q);
    if (s === 0 && d.description?.toLowerCase().includes(q)) s = 0.05;
    if (s > 0) hits.push({ d, s });
  }
  hits.sort((a, b) => b.s - a.s);
  return hits.slice(0, limit).map((h) => h.d);
}

/** Groups by their best enabled match for `query`, best first; render order when the query is empty or on ties. */
export function rankGroups<G, T>(groups: [G, T[]][], query: string, rankable: (t: T) => Rankable, score = defaultFilter): [G, T[]][] {
  if (!query.trim()) return groups;
  const best = (items: T[]) =>
    Math.max(
      0,
      ...items
        .map(rankable)
        .filter((r) => !r.disabled)
        .map((r) => score(r.value, query, r.keywords)),
    );
  return groups
    .map((g, i) => ({ g, i, s: best(g[1]) }))
    .sort((a, b) => b.s - a.s || a.i - b.i)
    .map((x) => x.g);
}
