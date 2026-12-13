// One-click wiring (docs/12-ui-ux.md #4): for every database in the environment that
// exports a connection URL and that this service doesn't reference yet, a suggestion
// that stages `REDIS_URL=${{ Redis.REDIS_URL }}`. The reference is what draws the
// wire (D42), so connecting is just adding the variable. Pure, tested in vars.test.ts.
import type { CatalogResource, ID, VariableCatalog } from "@/api/types";
import { referencedIds, type CatalogIndex } from "./refs";
import { ref } from "./suggest";

export interface Connection {
  resource: CatalogResource;
  /** The exported key it references. */
  key: string;
  /** The variable it adds to this service. */
  name: string;
  value: string;
}

/** The URL key to wire: DATABASE_URL first, then any other *_URL. Template databases keep
 *  their connection URLs as their own variables (kind "user"), image databases as exports. */
function urlKey(r: CatalogResource): string | undefined {
  const urls = r.keys.filter((k) => (k.kind === "export" || k.kind === "user") && /_URL$/.test(k.name)).map((k) => k.name);
  return urls.find((k) => k === "DATABASE_URL") ?? urls.find((k) => !/PUBLIC|EXTERNAL/.test(k)) ?? urls[0];
}

export function connections(catalog: VariableCatalog, idx: CatalogIndex, selfId: ID, ownValues: Iterable<string | undefined>, taken: ReadonlySet<string>): Connection[] {
  const wired = referencedIds(idx, selfId, ownValues);
  const out: Connection[] = [];
  const used = new Set(taken);
  for (const r of catalog.resources) {
    if (r.id === selfId || r.kind !== "database" || wired.has(r.id)) continue;
    const key = urlKey(r);
    if (!key) continue;
    // A second Postgres would clash on DATABASE_URL: prefix the name of the database.
    const name = used.has(key) ? `${r.name.toUpperCase().replace(/[^A-Z0-9]+/g, "_").replace(/^_|_$/g, "")}_${key}` : key;
    if (used.has(name)) continue;
    used.add(name);
    out.push({ resource: r, key, name, value: ref(`${r.ref}.${key}`) });
  }
  return out;
}
