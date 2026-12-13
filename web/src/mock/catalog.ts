// The mock's GET /v1/environments/{id}/variables/catalog and the variable-derived
// references behind wires (D42), following core/api/varrefs.go.
import type { CatalogKey, Resource, Variable, VariableCatalog } from "@/api/types";
import { FUNCTIONS, PLATFORM } from "@/panel/vars/platform";
import { tokenize } from "@/panel/vars/refs";

export const MOCK_VERSION = "0.1.0-mock";

// shortcut: image-name table until templates declare exports (P1), same as the server.
const exportsByImage: Record<string, Record<string, { value: string; description: string }>> = {
  postgres: { DATABASE_URL: { value: "postgresql://${{ POSTGRES_USER }}:${{ POSTGRES_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:5432/${{ POSTGRES_DB }}", description: "Connection URL of this Postgres database on the private network" } },
  redis: { REDIS_URL: { value: "redis://default:${{ REDIS_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:6379", description: "Connection URL of this Redis on the private network" } },
  mongo: { MONGO_URL: { value: "mongodb://${{ MONGO_INITDB_ROOT_USERNAME }}:${{ MONGO_INITDB_ROOT_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:27017", description: "Connection URL of this MongoDB on the private network" } },
};
exportsByImage.valkey = exportsByImage.redis!;

const imageName = (image: string) => image.split("@")[0]!.split("/").at(-1)!.split(":")[0]!.toLowerCase();

export function platformValues(r: Resource, envName: string, projectName: string, envId: string, projectId: string): Record<string, string> {
  const v: Record<string, string> = {
    KILD: "1",
    KILD_PROJECT_NAME: projectName,
    KILD_PROJECT_ID: projectId,
    KILD_ENVIRONMENT_NAME: envName,
    KILD_ENVIRONMENT_ID: envId,
    KILD_SERVICE_NAME: r.name,
    KILD_SERVICE_ID: r.id,
    KILD_PRIVATE_DOMAIN: r.internalHost,
    KILD_VERSION: MOCK_VERSION,
  };
  if (r.url) v.KILD_PUBLIC_DOMAIN = r.url.replace(/^\w+:\/\//, "").replace(/[/:].*$/, "");
  return v;
}

export function buildCatalog(
  envId: string,
  resources: Resource[],
  varsOf: (rid: string) => Variable[],
  shared: Variable[],
  names: { env: string; project: string; projectId: string },
): VariableCatalog {
  const key = (v: Variable, kind: CatalogKey["kind"]): CatalogKey => ({ name: v.name, kind, sealed: v.sealed, ...(v.sealed ? {} : { value: v.value ?? "" }) });
  return {
    environmentId: envId,
    resources: [...resources]
      .sort((a, b) => a.name.toLowerCase().localeCompare(b.name.toLowerCase()))
      .map((r) => {
        const user = varsOf(r.id).filter((v) => !v.platform);
        const own = new Set(user.map((v) => v.name));
        const exp = Object.entries(r.source?.image ? (exportsByImage[imageName(r.source.image)] ?? {}) : {})
          .filter(([k]) => !own.has(k))
          .map(([name, e]): CatalogKey => ({ name, kind: "export", value: e.value, description: e.description, sealed: false }));
        const pv = platformValues(r, names.env, names.project, envId, names.projectId);
        const platform = PLATFORM.filter((p) => pv[p.name] !== undefined).map((p): CatalogKey => ({ name: p.name, kind: "platform", value: pv[p.name], description: p.description, sealed: false, ...(p.alias ? { alias: p.alias } : {}) }));
        const hostname = r.hostname || r.internalHost.replace(/\.internal$/, "");
        return {
          id: r.id,
          name: r.name,
          ref: /^[A-Za-z0-9_-]+$/.test(r.name) ? r.name : hostname,
          kind: r.kind,
          icon: r.icon,
          hostname,
          keys: [...user.sort((a, b) => a.name.localeCompare(b.name)).map((v) => key(v, "user")), ...exp, ...platform],
        };
      }),
    shared: [...shared].sort((a, b) => a.name.localeCompare(b.name)).map((v) => key(v, "shared")),
    functions: FUNCTIONS,
  };
}

/** Ids of other resources each resource references through its variables (wires come from these, D42). */
/** Every `${{ Service.VAR }}` edge: which variable (`key`) of `from` points at `to` (D42: wires say why they exist). */
export function variableRefKeys(resources: Resource[], varsOf: (rid: string) => Variable[]): { from: string; to: string; key: string }[] {
  const byNs = new Map<string, string>();
  for (const r of resources) byNs.set((r.hostname || r.internalHost.replace(/\.internal$/, "")).toLowerCase(), r.id);
  for (const r of resources) byNs.set(r.name.toLowerCase(), r.id);
  const out: { from: string; to: string; key: string }[] = [];
  const seen = new Set<string>();
  for (const r of resources)
    for (const v of varsOf(r.id))
      if (v.value?.includes("${{"))
        for (const t of tokenize(v.value)) {
          if (t.kind !== "ref" || t.ns === undefined) continue;
          const id = byNs.get(t.ns.toLowerCase());
          const k = `${r.id}|${id}|${v.name}`;
          if (!id || id === r.id || seen.has(k)) continue;
          seen.add(k);
          out.push({ from: r.id, to: id, key: v.name });
        }
  return out;
}

export function variableReferences(resources: Resource[], varsOf: (rid: string) => Variable[]): Map<string, string[]> {
  const out = new Map<string, string[]>(resources.map((r) => [r.id, []]));
  for (const e of variableRefKeys(resources, varsOf)) {
    const ids = out.get(e.from)!;
    if (!ids.includes(e.to)) ids.push(e.to);
  }
  for (const ids of out.values()) ids.sort();
  return out;
}
