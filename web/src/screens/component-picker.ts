// Components › Add's picker: the catalog grouped by kind, each component with
// what this instance already knows about it (installed instances, the kind's
// default, the setup wizard's "needs setup" and "not on this host" verdicts).
import type { ComponentCatalogItem, ComponentInstance } from "@/api/types";
import { kindLabel } from "./component-state";
import type { ComponentProposal } from "./doctor-api";

export interface PickerRow {
  item: ComponentCatalogItem;
  kind: string;
  /** Instances of this component that exist already (another one can still be added). */
  installed: number;
  /** One of them is its kind's default. */
  isDefault: boolean;
  /** Needs credentials or an endpoint first: what. */
  needsSetup?: string;
  /** This host can't run it: why. */
  unavailable?: string;
}

export interface PickerGroup {
  kind: string;
  label: string;
  rows: PickerRow[];
}

/** "c/docker" → "c". */
export const kindOf = (component: string) => component.split("/")[0]!;

// The order a deployment needs them (the setup wizard's), then the rest alphabetically.
const order = ["g", "src", "b", "bc", "c", "net", "n", "ingress", "e", "o", "v", "s"];
const rank = (kind: string) => (order.includes(kind) ? order.indexOf(kind) : order.length);

/** The kind's current default instance, if any. */
export function kindDefault(instances: ComponentInstance[], kind: string): ComponentInstance | undefined {
  return instances.find((i) => i.isDefault && kindOf(i.component) === kind);
}

export function pickerRow(item: ComponentCatalogItem, instances: ComponentInstance[], proposals: ComponentProposal[]): PickerRow {
  const mine = instances.filter((i) => i.component === item.component);
  const p = proposals.find((x) => x.component === item.component);
  return {
    item,
    kind: kindOf(item.component),
    installed: mine.length,
    isDefault: mine.some((i) => i.isDefault),
    needsSetup: p?.needsSetup ? p.reason || "Needs credentials or an endpoint first: fill in its settings." : undefined,
    unavailable: item.unavailable || (p && !p.available ? p.reason || "This host can't run it." : undefined),
  };
}

/** Every token of the query must appear in the name, id, kind or description. Development fakes are never listed. */
export function pickerGroups(catalog: ComponentCatalogItem[], instances: ComponentInstance[], proposals: ComponentProposal[], query = ""): PickerGroup[] {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean);
  const groups = new Map<string, PickerRow[]>();
  for (const item of catalog) {
    if (item.component.endsWith("/fake")) continue;
    const kind = kindOf(item.component);
    const hay = `${item.displayName} ${item.component} ${kind} ${kindLabel[kind] ?? ""} ${item.description ?? ""}`.toLowerCase();
    if (!words.every((w) => hay.includes(w))) continue;
    groups.set(kind, [...(groups.get(kind) ?? []), pickerRow(item, instances, proposals)]);
  }
  return [...groups]
    .map(([kind, rows]) => ({
      kind,
      label: kindLabel[kind] ?? kind,
      // Ones this host can run first, then by name.
      rows: rows.toSorted((a, b) => Number(!!a.unavailable) - Number(!!b.unavailable) || a.item.displayName.localeCompare(b.item.displayName)),
    }))
    .toSorted((a, b) => rank(a.kind) - rank(b.kind) || a.kind.localeCompare(b.kind));
}
