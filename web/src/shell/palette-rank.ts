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
