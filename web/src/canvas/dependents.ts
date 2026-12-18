// What a delete does to start order (dependsOn): the resources outside the
// deleted set that wait for one in it, and an order that deletes dependents
// before what they wait for. Mirrors core/api dependentPatches/dependentsFirst. Pure, so tested.
import type { Dependency, ID, Resource } from "@/api/types";

export interface DependentRow {
  /** The resource that waits. */
  resource: Resource;
  /** The deleted resources it waits for, and how. */
  waitsFor: { resource: Resource; condition?: Dependency["condition"] }[];
  /** Its dependsOn now, to restore on Undo. */
  before: Dependency[];
}

/** Resources outside `ids` whose dependsOn names one of `ids`, by name. */
export function dependentsOf(resources: Resource[], ids: ID[]): DependentRow[] {
  const gone = new Map(resources.filter((r) => ids.includes(r.id)).map((r) => [r.id, r]));
  const rows: DependentRow[] = [];
  for (const r of resources) {
    if (gone.has(r.id)) continue;
    const waitsFor = (r.dependsOn ?? []).flatMap((d) => {
      const t = gone.get(d.service);
      return t ? [{ resource: t, condition: d.condition }] : [];
    });
    if (waitsFor.length) rows.push({ resource: r, waitsFor, before: r.dependsOn ?? [] });
  }
  return rows.sort((a, b) => a.resource.name.localeCompare(b.resource.name));
}

/** `ids` reordered so whatever waits for a resource is deleted before it (the server checks each delete alone). */
export function dependentsFirst(resources: Resource[], ids: ID[]): ID[] {
  const byId = new Map(resources.map((r) => [r.id, r]));
  const done = new Set<ID>();
  const out: ID[] = [];
  const visit = (id: ID) => {
    if (done.has(id)) return;
    done.add(id);
    for (const o of ids) if (!done.has(o) && byId.get(o)?.dependsOn?.some((d) => d.service === id)) visit(o);
    out.push(id);
  };
  ids.forEach(visit);
  return out;
}
