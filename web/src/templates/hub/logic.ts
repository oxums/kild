// Pure logic behind the template hub (tested in logic.test.ts): the search
// index and fuzzy search with highlight hits, faceted filters with counts,
// the URL form of the view, roving focus in the card grid, close matches for
// an unknown id, the services diagram's layout and the Report broken link.
// Search is client-side (the server sends every card once); the index is built
// once per list, so a keystroke only runs the match loop.
import { fuzzy } from "@/panel/vars/fuzzy";
import { categoryOrder } from "../logic";
import type { HubEntry, HubService } from "./types";

// ---------------------------------------------------------------- search

/** One card, its search fields lowercased once. */
export interface HubDoc {
  e: HubEntry;
  /** Position in the server's order (bundled first, in index order). */
  i: number;
  desc: string;
  tags: string[];
  /** Service names and images, space separated. */
  svc: string;
}

export interface HubHit {
  e: HubEntry;
  i: number;
  score: number;
  /** Matched character indexes of the title and description, for highlighting. */
  titleHits: number[];
  descHits: number[];
}

export function indexHub(list: HubEntry[]): HubDoc[] {
  return list.map((e, i) => ({
    e,
    i,
    desc: (e.description ?? "").toLowerCase(),
    tags: (e.tags ?? []).map((t) => t.toLowerCase()),
    svc: (e.services ?? []).map((s) => `${s.name} ${s.image ?? ""}`).join(" ").toLowerCase(),
  }));
}

const range = (from: number, n: number) => Array.from({ length: n }, (_, k) => from + k);

/**
 * Every word must match the title or id (fuzzy, in order), a tag, a service
 * name or image, or the description (as written). Title hits rank highest;
 * ties keep the server's order. An empty query keeps every card in order.
 */
export function searchHub(docs: HubDoc[], q: string): HubHit[] {
  const words = q.toLowerCase().split(/\s+/).filter(Boolean);
  if (!words.length) return docs.map((d) => ({ e: d.e, i: d.i, score: 0, titleHits: [], descHits: [] }));
  const out: HubHit[] = [];
  for (const d of docs) {
    let score = 0;
    const titleHits: number[] = [];
    const descHits: number[] = [];
    let all = true;
    for (const w of words) {
      let best = -Infinity;
      const t = fuzzy(w, d.e.title);
      if (t) {
        best = 60 + t.score;
        titleHits.push(...t.hits);
      }
      const id = fuzzy(w, d.e.id);
      if (id) best = Math.max(best, 50 + id.score);
      if (d.tags.some((x) => x.startsWith(w))) best = Math.max(best, 40);
      else if (d.tags.some((x) => x.includes(w))) best = Math.max(best, 25);
      if (d.svc.includes(w)) best = Math.max(best, 20);
      const at = d.desc.indexOf(w);
      if (at >= 0) {
        best = Math.max(best, 10);
        descHits.push(...range(at, w.length));
      }
      if (best === -Infinity) {
        all = false;
        break;
      }
      score += best;
    }
    if (all) out.push({ e: d.e, i: d.i, score, titleHits, descHits });
  }
  return out.sort((a, b) => b.score - a.score || a.i - b.i);
}

// ---------------------------------------------------------------- filters

export interface HubFilter {
  /** One category, or every one. */
  cat?: string;
  /** Every one of these tags (narrowing). */
  tags: string[];
}

const hasTags = (e: HubEntry, tags: string[]) => tags.every((t) => e.tags?.includes(t));

export const filterHits = (hits: HubHit[], f: HubFilter) => hits.filter((h) => (!f.cat || h.e.category === f.cat) && hasTags(h.e, f.tags));

export interface Facet {
  value: string;
  count: number;
}

/**
 * The rail's counts for the searched cards: a category counts the cards it
 * would show with the chosen tags; a tag the cards it would leave with the
 * chosen category and tags. Chosen ones stay listed at 0 so they can be cleared.
 */
export function facets(hits: HubHit[], f: HubFilter, configuredOrder: string[]): { cats: Facet[]; tags: Facet[]; total: number } {
  const cats = new Map<string, number>();
  const tags = new Map<string, number>();
  let total = 0;
  for (const h of hits) {
    if (!hasTags(h.e, f.tags)) continue;
    total++;
    cats.set(h.e.category, (cats.get(h.e.category) ?? 0) + 1);
    if (f.cat && h.e.category !== f.cat) continue;
    for (const t of new Set(h.e.tags ?? [])) tags.set(t, (tags.get(t) ?? 0) + 1);
  }
  if (f.cat && !cats.has(f.cat)) cats.set(f.cat, 0);
  for (const t of f.tags) if (!tags.has(t)) tags.set(t, 0);
  const catList = categoryOrder([...cats.keys()].map((category) => ({ category })), configuredOrder).map((value) => ({ value, count: cats.get(value) ?? 0 }));
  const tagList = [...tags].map(([value, count]) => ({ value, count })).sort((a, b) => b.count - a.count || a.value.localeCompare(b.value));
  return { cats: catList, tags: tagList, total };
}

// ---------------------------------------------------------------- the URL

/** /templates?q=&cat=&tags=a,b: a link reproduces the view. */
export interface HubSearch {
  /** With /templates/<id>: whose template, as two workspaces may use one id. */
  ws?: string;
  q?: string;
  cat?: string;
  tags?: string;
}

export const tagsOf = (s: HubSearch) => (s.tags ?? "").split(",").map((t) => t.trim()).filter(Boolean);

/** The search params for a view; empty ones are dropped so the URL stays short. */
export function hubSearch(q: string, f: HubFilter): HubSearch {
  return { ...(q && { q }), ...(f.cat && { cat: f.cat }), ...(f.tags.length && { tags: [...new Set(f.tags)].join(",") }) };
}

export const toggleTag = (tags: string[], t: string) => (tags.includes(t) ? tags.filter((x) => x !== t) : [...tags, t]);

// ---------------------------------------------------------------- keyboard

/**
 * Where a key moves focus in a grid of `n` cards, `cols` per row (WAI-ARIA
 * APG layout grid): arrows by one, Home/End to the row's ends, Ctrl/⌘ +
 * Home/End to the first and last card. Edges hold; Down from a row above a
 * shorter last row lands on the last card. null: not a move key.
 */
export function gridMove(i: number, key: string, cols: number, n: number, mod = false): number | null {
  if (n <= 0) return null;
  const c = Math.max(1, cols);
  const rowStart = i - (i % c);
  switch (key) {
    case "ArrowRight":
      return Math.min(i + 1, n - 1);
    case "ArrowLeft":
      return Math.max(i - 1, 0);
    case "ArrowDown":
      return i + c < n ? i + c : rowStart + c < n ? n - 1 : i;
    case "ArrowUp":
      return i - c >= 0 ? i - c : i;
    case "Home":
      return mod ? 0 : rowStart;
    case "End":
      return mod ? n - 1 : Math.min(rowStart + c - 1, n - 1);
    default:
      return null;
  }
}

// ---------------------------------------------------------------- unknown ids

/** Levenshtein distance, two rows. */
export function editDistance(a: string, b: string): number {
  let prev = range(0, b.length + 1);
  for (let i = 1; i <= a.length; i++) {
    const cur = [i];
    for (let j = 1; j <= b.length; j++) cur[j] = Math.min(prev[j]! + 1, cur[j - 1]! + 1, prev[j - 1]! + (a[i - 1] === b[j - 1] ? 0 : 1));
    prev = cur;
  }
  return prev[b.length]!;
}

/**
 * The cards closest to an id that matched none: by fuzzy score on the id and
 * title (either way round, so "postgress" finds "postgres"), else by edit
 * distance on the id. At most `n`, best first.
 */
export function closeMatches(list: HubEntry[], id: string, n: number): HubEntry[] {
  const want = id.toLowerCase();
  if (!want || n <= 0) return [];
  const scored = list
    .map((e, i) => {
      const s = [fuzzy(want, e.id), fuzzy(want, e.title), want.length >= 3 ? fuzzy(e.id, want) : null].reduce((m, x) => (x ? Math.max(m, x.score) : m), -Infinity);
      return { e, i, s };
    })
    .filter((x) => x.s > -Infinity);
  if (scored.length) return scored.sort((a, b) => b.s - a.s || a.i - b.i).slice(0, n).map((x) => x.e);
  return list
    .map((e, i) => ({ e, i, d: editDistance(want, e.id.toLowerCase()) }))
    .sort((a, b) => a.d - b.d || a.i - b.i)
    .slice(0, n)
    .map((x) => x.e);
}

// ---------------------------------------------------------------- card and sheet

/** "database" → "Database". */
export const categoryLabel = (c: string) => (c ? c.charAt(0).toUpperCase() + c.slice(1) : "Other");

/** "1 service", "3 services · 1 volume". */
export function hubSummary(e: HubEntry): string {
  const n = (e.services ?? []).filter((s) => s.kind !== "volume").length;
  const parts = [`${n} service${n === 1 ? "" : "s"}`];
  if (e.volumes) parts.push(`${e.volumes} volume${e.volumes === 1 ? "" : "s"}`);
  if (e.buckets) parts.push(`${e.buckets} bucket${e.buckets === 1 ? "" : "s"}`);
  return parts.join(" · ");
}

/** "Asks 4 things, 1 required" or "Asks nothing: deploys as is". */
export function asksText(e: HubEntry): string {
  const n = e.inputs ?? 0;
  if (!n) return "Asks nothing: deploys with its defaults";
  return `Asks ${n} thing${n === 1 ? "" : "s"}${e.required ? `, ${e.required} required` : ""}`;
}

export interface DiagramNode {
  s: HubService;
  col: number;
  row: number;
}

/**
 * Columns for the services diagram: services nothing depends on (the entry
 * points) on the left, what they depend on to the right, so every arrow
 * (dependent → dependency) points right. Unknown keys and cycles are ignored.
 */
export function diagramLayout(services: HubService[]): { nodes: DiagramNode[]; edges: { from: string; to: string }[]; cols: number; rows: number } {
  const keys = new Set(services.map((s) => s.key));
  const edges = services.flatMap((s) => (s.dependsOn ?? []).filter((d) => keys.has(d) && d !== s.key).map((d) => ({ from: s.key, to: d })));
  const col = new Map(services.map((s) => [s.key, 0]));
  // Longest path from an entry point; at most n passes, so a cycle can't loop forever.
  for (let pass = 0; pass < services.length; pass++) {
    let moved = false;
    for (const { from, to } of edges) {
      const want = col.get(from)! + 1;
      if (want > col.get(to)! && want < services.length) {
        col.set(to, want);
        moved = true;
      }
    }
    if (!moved) break;
  }
  const perCol = new Map<number, number>();
  const nodes = services.map((s) => {
    const c = col.get(s.key)!;
    const row = perCol.get(c) ?? 0;
    perCol.set(c, row + 1);
    return { s, col: c, row };
  });
  return { nodes, edges, cols: Math.max(1, ...[...perCol.keys()].map((c) => c + 1)), rows: Math.max(1, ...perCol.values()) };
}

/** The Report broken link: `<url>?title=…&body=…`; null when ui.templates.report_url is empty. */
export function reportUrl(base: string, e: Pick<HubEntry, "id" | "title" | "broken" | "private">, error?: string): string | null {
  const url = base.trim();
  if (!url) return null;
  const why = error ?? (e.broken ? `${e.broken.what}: ${e.broken.why}` : "");
  const body = [`Template: ${e.title} (${e.id})${e.private ? ", a workspace template" : ""}`, ...(why ? [`Error: ${why}`] : []), "", "What I did:", "", "What I expected:"].join("\n");
  return `${url}${url.includes("?") ? "&" : "?"}title=${encodeURIComponent(`Template ${e.id} is broken`)}&body=${encodeURIComponent(body)}`;
}

/** The workspace new templates go to: the open project's, else the last one's, else the first. */
export function currentWorkspace(projects: { id: string; workspaceId: string }[], projectId?: string, lastProjectId?: string): string | undefined {
  return (projects.find((p) => p.id === projectId) ?? projects.find((p) => p.id === lastProjectId) ?? projects[0])?.workspaceId;
}

/** The card a /templates/<id> link opens: the one of the link's workspace (?ws=), the bundled one, else the current workspace's, else any workspace's. */
export function findEntry(list: HubEntry[], id: string, workspace?: string, linked?: string): HubEntry | undefined {
  const same = list.filter((e) => e.id === id);
  return (linked && same.find((e) => e.workspaceId === linked)) || (same.find((e) => !e.private) ?? same.find((e) => e.workspaceId === workspace) ?? same[0]);
}
