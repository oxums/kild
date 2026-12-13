// Stages a plan: one create per item, then its variables (wires follow from
// them, D42) and, for a volume, its attachment. Nothing deploys here; the
// canvas bar's staged changes do that.
import { api } from "@/api/api";
import { getSetting } from "@/settings/store";
import { toast } from "@/ui/toast";
import { canvasHandle } from "../handle";
import { layered } from "../layout";
import * as ops from "../ops";
import type { StageItem } from "./plan";

/** Top-left position that centres a new card in the current view (or where the user right-clicked), nudged off other cards. */
function spot() {
  const c = canvasHandle.get()?.center() ?? { x: 0, y: 0 };
  const w = getSetting("ui.canvas.node.width");
  const h = getSetting("ui.canvas.node.height");
  const off = getSetting("ui.canvas.duplicate_offset");
  const rs = ops.view(canvasHandle.get()?.envId ?? "")?.resources ?? [];
  // A spot is free when the new card plus a gap would not overlap any card.
  const free = (x: number, y: number) => !rs.some((r) => Math.abs(r.position.x - x) < w + off && Math.abs(r.position.y - y) < h + off);
  const x0 = Math.round(c.x - w / 2);
  const y0 = Math.round(c.y - h / 2);
  // Search rings of card-sized cells around the centre, nearest first.
  for (let ring = 0; ring < 6; ring++)
    for (let j = -ring; j <= ring; j++)
      for (let i = -ring; i <= ring; i++) {
        if (Math.max(Math.abs(i), Math.abs(j)) !== ring) continue;
        const x = x0 + i * (w + off);
        const y = y0 + j * (h + off);
        if (free(x, y)) return { x, y };
      }
  return { x: x0, y: y0 };
}

/** Positions by item name: one card at the free spot, a stack laid out like auto-layout around it. */
export function place(items: StageItem[]): Record<string, { x: number; y: number }> {
  const start = spot();
  if (items.length === 1) return { [items[0]!.name]: start };
  const h = getSetting("ui.canvas.node.height");
  // shortcut: only the first card's spot is checked for room; a big import may overlap cards nearby until auto-layout.
  const pos = layered(
    items.map((i, k) => ({ id: i.name, refs: i.dependsOn ?? [], x: 0, y: k, h })),
    getSetting("ui.canvas.node.width"),
    getSetting("ui.canvas.layout.gap_x"),
    getSetting("ui.canvas.layout.gap_y"),
  );
  // Centre the block on the spot, so a big import grows around where you were looking.
  const xs = Object.values(pos).map((p) => p.x);
  const ys = Object.values(pos).map((p) => p.y);
  const dx = start.x - (Math.min(...xs) + Math.max(...xs)) / 2;
  const dy = start.y - (Math.min(...ys) + Math.max(...ys)) / 2;
  return Object.fromEntries(Object.entries(pos).map(([k, p]) => [k, { x: Math.round(p.x + dx), y: Math.round(p.y + dy) }]));
}

/** Stages every item; resolves to the new ids. Throws (after ops showed why) if the first create fails. */
export async function stagePlan(envId: string, items: StageItem[]): Promise<string[]> {
  const at = place(items);
  const ids = new Map<string, string>();
  for (const it of items) {
    let group = it.group;
    if (it.newGroup) {
      const g = await ops.createSizeGroup(envId, it.newGroup.name, it.newGroup.maxBytes);
      if ("error" in g) {
        toast({ title: `Couldn't make size group ${it.newGroup.name}`, description: g.error, tone: "danger" });
        throw new Error(g.error);
      }
      group = g.id;
    }
    const id = await ops
      .create({ environmentId: envId, name: it.name, kind: it.kind, icon: it.icon, source: it.source, config: it.config, position: at[it.name]! })
      .catch(async (e: unknown) => {
        // The volume didn't stage: don't leave the group staged for it behind, empty.
        if (it.newGroup && group) await api.stageGroup(envId, { id: group, delete: true }).catch(() => {});
        throw e;
      });
    if (!id) continue;
    ids.set(it.name, id);
    if (group) await ops.stageUpdate(envId, id, { volumeGroup: group }, `Couldn't put ${it.name} in its size group`).catch(() => {});
    if (it.variables) await ops.stageUpdate(envId, id, { variables: it.variables }, `Couldn't add the variables of ${it.name}`).catch(() => {});
    // An attached volume becomes a tab of its service; its id still selects (and opens) that tab.
    if (it.attachTo) await ops.attachVolume(envId, it.attachTo, id, it.mountPath);
  }
  return [...ids.values()];
}
