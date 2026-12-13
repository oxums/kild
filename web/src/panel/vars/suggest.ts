// What the reference autocomplete lists, as plain data (rendered by
// RefSuggest.tsx). Structure, from the owner's brief:
//   [icon] Redis ›         one group per other service: its variables, exports and Kild values
//   This service ›         own variables → `${{ VAR }}`
//   Shared ›               the environment's shared variables → `${{ shared.KEY }}`
//   KILD_… (flat)          this service's Kild values → `${{ KILD_… }}`
//   secret() randomInt()   template functions, with argument hints
// Typing filters fuzzily (./fuzzy.ts). Without a dot, matching entries from
// inside the groups are listed too ("deep" matches, like VS Code's suggest);
// `${{ redis.` opens Redis's group and filters inside it.
import type { CatalogKey, CatalogKeyKind, CatalogResource, ID, Icon } from "@/api/types";
import { fuzzy } from "./fuzzy";
import { resolveNode, resourceForNs, SEALED_MASK, type CatalogIndex } from "./refs";

export const SELF = "@self";
export const SHARED = "@shared";

export type SuggestItem =
  | { kind: "label"; id: string; label: string }
  | { kind: "group"; id: string; label: string; hits: number[]; icon?: Icon; resource?: CatalogResource; count: number; hint?: string }
  | {
      kind: "key";
      id: string;
      label: string;
      hits: number[];
      /** Where it lives, for deep matches: "Redis", "Shared", "This service". */
      path?: string;
      resource?: CatalogResource;
      tone: CatalogKeyKind;
      description?: string;
      preview?: string;
      sealed: boolean;
      insert: string;
    }
  | { kind: "fn"; id: string; label: string; hits: number[]; signature: string; description: string; insert: string; back: number };

export type Pickable = Exclude<SuggestItem, { kind: "label" }>;
export const pickable = (i: SuggestItem | undefined): i is Pickable => !!i && i.kind !== "label";

export const ref = (inner: string) => `\${{ ${inner} }}`;

interface Opts {
  previews: boolean;
  depth: number;
}

function keyItem(idx: CatalogIndex, group: string, k: CatalogKey, q: string, o: Opts, res?: CatalogResource, path?: string): SuggestItem | null {
  const m = fuzzy(q, k.name) ?? (k.alias ? fuzzy(q, k.alias) && { score: 0, hits: [] } : null);
  if (!m) return null;
  const node = group === SHARED ? `shared/${k.name}` : `${res?.id}/${k.name}`;
  const insert = group === SHARED ? ref(`shared.${k.name}`) : group === SELF ? ref(k.name) : ref(`${res!.ref}.${k.name}`);
  return {
    kind: "key",
    id: `${group}:${k.name}`,
    label: k.name,
    hits: m.hits,
    path,
    resource: res,
    tone: k.kind,
    description: k.description,
    preview: o.previews ? (k.sealed ? SEALED_MASK : resolveNode(idx, node, o.depth)) : undefined,
    sealed: k.sealed,
    insert,
  };
}

/** Keys of a group, filtered by `q`, best first when filtering. */
export function groupItems(idx: CatalogIndex, selfId: ID, group: string, q: string, o: Opts): SuggestItem[] {
  const res = group === SELF ? idx.byId.get(selfId) : group === SHARED ? undefined : idx.byId.get(group);
  const keys = group === SHARED ? idx.catalog.shared : group === SELF ? (res?.keys.filter((k) => k.kind === "user") ?? []) : (res?.keys ?? []);
  const scored = keys.flatMap((k) => {
    const item = keyItem(idx, group, k, q, o, res);
    return item ? [{ item, score: fuzzy(q, k.name)?.score ?? 0 }] : [];
  });
  if (q) scored.sort((a, b) => b.score - a.score);
  return scored.map((s) => s.item);
}

/** The group a typed namespace opens: "shared", a service name or hostname. */
export function groupForNs(idx: CatalogIndex, selfId: ID, ns: string): string | null {
  if (ns.toLowerCase() === "shared") return SHARED;
  const r = resourceForNs(idx, ns);
  return r ? (r.id === selfId ? SELF : r.id) : null;
}

export function rootItems(idx: CatalogIndex, selfId: ID, q: string, o: Opts & { deep: number }): SuggestItem[] {
  const self = idx.byId.get(selfId);
  const out: SuggestItem[] = [];
  const others = idx.catalog.resources.filter((r) => r.id !== selfId);
  for (const r of others) {
    const byName = fuzzy(q, r.name);
    if (byName ?? fuzzy(q, r.ref)) out.push({ kind: "group", id: r.id, label: r.name, hits: byName?.hits ?? [], icon: r.icon, resource: r, count: r.keys.length });
  }
  const ownCount = self?.keys.filter((k) => k.kind === "user").length ?? 0;
  const thisM = fuzzy(q, "This service") ?? (self ? fuzzy(q, self.name) && { score: 0, hits: [] } : null);
  if (thisM) out.push({ kind: "group", id: SELF, label: "This service", hits: thisM.hits, count: ownCount, hint: self?.name });
  const sharedM = fuzzy(q, "Shared");
  if (sharedM) out.push({ kind: "group", id: SHARED, label: "Shared", hits: sharedM.hits, count: idx.catalog.shared.length });

  const platform = (self?.keys ?? []).filter((k) => k.kind === "platform");
  const flats = platform.flatMap((k) => {
    const item = keyItem(idx, SELF, k, q, o, self);
    return item ? [item] : [];
  });
  if (flats.length) out.push({ kind: "label", id: "l:kild", label: "Added by Kild" }, ...flats);

  const fns = idx.catalog.functions.flatMap((f): SuggestItem[] => {
    const m = fuzzy(q, f.name);
    return m ? [{ kind: "fn", id: `fn:${f.name}`, label: f.name, hits: m.hits, signature: f.signature, description: f.description, insert: ref(`${f.name}()`), back: 4 }] : [];
  });
  if (fns.length) out.push({ kind: "label", id: "l:fn", label: "Functions" }, ...fns);

  if (q && o.deep > 0) {
    const deep: { item: SuggestItem; score: number }[] = [];
    const add = (group: string, keys: CatalogKey[], path: string, res?: CatalogResource) => {
      for (const k of keys) {
        const m = fuzzy(q, k.name);
        if (!m) continue;
        const item = keyItem(idx, group, k, q, o, res, path);
        if (item) deep.push({ item: { ...item, id: `deep:${item.id}` }, score: m.score });
      }
    };
    for (const r of others) add(r.id, r.keys, r.name, r);
    if (self) add(SELF, self.keys.filter((k) => k.kind === "user"), "This service", self);
    add(SHARED, idx.catalog.shared, "Shared");
    deep.sort((a, b) => b.score - a.score);
    if (deep.length) out.push({ kind: "label", id: "l:deep", label: "Variables" }, ...deep.slice(0, o.deep).map((d) => d.item));
  }
  return out;
}
