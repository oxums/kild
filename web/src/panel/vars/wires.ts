// A reference to another service is what draws a wire on the canvas (D42).
// After variables are staged, the canvas shows the new wires at once: the
// server derives the same references from the draft on the next view, but
// doesn't broadcast draft resources, so the cached view is patched here.
// A wire that also carries traffic stays when its reference goes.
import { qk } from "@/api/queries";
import type { EnvironmentView, ID } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { setVarWire } from "@/canvas/wireset";

export function syncReferenceWires(envId: ID, self: ID, before: Set<ID>, after: Set<ID>): void {
  const removed = [...before].filter((id) => !after.has(id));
  const added = [...after].filter((id) => !before.has(id));
  if (!removed.length && !added.length) return;
  queryClient.setQueryData<EnvironmentView>(qk.env(envId), (v) => {
    if (!v) return v;
    const resources = v.resources.map((r) => {
      if (r.id !== self) return r;
      const refs = new Set(r.references.filter((id) => !removed.includes(id)));
      for (const id of added) refs.add(id);
      return { ...r, references: [...refs].sort() };
    });
    const ids = new Set(resources.map((r) => r.id));
    const byId = new Map(resources.map((r) => [r.id, r]));
    let wires = v.wires;
    // The pair keeps its variable side while the other end still references this one.
    for (const id of removed) wires = setVarWire(wires, self, id, !!byId.get(id)?.references.includes(self));
    for (const id of added) if (ids.has(id)) wires = setVarWire(wires, self, id, true);
    return { ...v, resources, wires };
  });
}
