// Closing and opening groups (docs/18 "Groups"). A closed group is a small folder at the place of its
// box; its cards are hidden and keep their places, and it names them (members), because membership by
// place would take in whatever is put down where they were. Opening gives them back, and moves what
// stands there now aside. Each of these is one undo step with everything it moved.
import { useQuery } from "@tanstack/react-query";
import { useMemo } from "react";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { pushUndo } from "@/lib/undo";
import { getSetting, useSetting } from "@/settings/store";
import type { Pt, Rect } from "./engine/math";
import { canvasHandle } from "./handle";
import { corners, evenBoxes, FOLDER, freeSpot, insideClosed, roomFor } from "./groups-geom";
import { deleteGroup, groupOf, groupsOf, moveGroups, saveGroup } from "./groups";
import type { Group, GroupPatch, GroupRect } from "./groups-api";
import { isNoteId, notesOf } from "./notes";
import { view } from "./ops";

/** What the size of a closed folder depends on. */
export interface ClosedLook {
  pad: number;
  header: number;
  tile: number;
  columns: number;
  max: number;
  radius: number;
  /** The services and notes of this environment. Members of other ones are not shown here. */
  has: Set<string>;
}

const resourceIds = (v: EnvironmentView) => v.resources.map((r) => r.id).join();

export function useClosedLook(envId: string): ClosedLook {
  const ids = useQuery({ ...envQuery(envId), select: resourceIds }).data ?? "";
  const pad = useSetting("ui.canvas.group.padding");
  const header = useSetting("ui.canvas.group.header_height");
  const tile = useSetting("ui.canvas.group.tile_size");
  const columns = useSetting("ui.canvas.group.tile_columns");
  const max = useSetting("ui.canvas.group.max_tiles");
  const radius = useSetting("ui.layout.radius");
  return useMemo(() => ({ pad, header, tile, columns, max, radius, has: new Set(ids.split(",")) }), [pad, header, tile, columns, max, radius, ids]);
}

const lookOf = (envId: string): ClosedLook => ({
  pad: getSetting("ui.canvas.group.padding"),
  header: getSetting("ui.canvas.group.header_height"),
  tile: getSetting("ui.canvas.group.tile_size"),
  columns: getSetting("ui.canvas.group.tile_columns"),
  max: getSetting("ui.canvas.group.max_tiles"),
  radius: getSetting("ui.layout.radius"),
  has: new Set(view(envId)?.resources.map((r) => r.id)),
});

let pen: CanvasRenderingContext2D | null | undefined;
const widths = new Map<string, number>();
/** Width of a name on a tab (.k-group-title). */
function nameWidth(t: string): number {
  let w = widths.get(t);
  if (w === undefined) {
    pen ??= document.createElement("canvas").getContext("2d");
    if (pen) pen.font = `600 13px ${getComputedStyle(document.body).fontFamily}`;
    w = pen ? pen.measureText(t).width : t.length * 7.5;
    if (document.fonts?.status !== "loading") widths.set(t, w);
  }
  return w;
}

/** How many tiles a closed group shows: one per service, the rest counted in the last, and one for all its notes. */
export function tileCount(members: readonly string[], look: ClosedLook): number {
  const n = members.filter((id) => look.has.has(id)).length;
  return Math.min(n, look.max) + (members.some(isNoteId) ? 1 : 0);
}

/** A closed folder: as wide as its tiles, or as its name asks for up to a full row of them. */
export function closedSize(g: Pick<Group, "title" | "icon" | "members">, look: ClosedLook): { w: number; h: number } {
  const n = Math.max(1, tileCount(g.members ?? [], look));
  const along = (k: number) => k * look.tile + (k - 1) * FOLDER.tileGap + 2 * look.pad;
  const card = 16 * look.radius; // --radius-lg
  const c = corners(card, card * FOLDER.tile, look.pad, look.header);
  const tab = 2 * FOLDER.inset + (g.icon?.kind ? 15 + FOLDER.gap : 0) + nameWidth(g.title) + FOLDER.gap + 10 + c.body + c.bend;
  return { w: Math.ceil(Math.max(along(Math.min(n, look.columns)), Math.min(tab, along(Math.max(4, look.columns))))), h: look.header + along(Math.ceil(n / look.columns)) };
}

/** The groups that are drawn: none inside a closed one, and these as small as they are seen. */
export function seenIn(groups: readonly Group[], look: ClosedLook): Group[] {
  const inside = insideClosed(groups);
  return groups.filter((g) => !inside.has(g.id)).map((g) => (g.folded ? { ...g, ...closedSize(g, look) } : g));
}
export const seenGroups = (envId: string) => seenIn(groupsOf(envId), lookOf(envId));

/** The groups as they are drawn, with even margins (ui.canvas.group.hug). */
export const boxesOf = (envId: string) => evenBoxes(seenGroups(envId), canvasHandle.get()?.cards() ?? [], getSetting("ui.canvas.group.padding"), getSetting("ui.canvas.group.header_height"), getSetting("ui.canvas.group.hug"));

/**
 * What one step on the canvas writes: the boxes in `to`, and every other box as it is drawn (`drawn`:
 * before the step). What is seen is what is stored then, so nested groups stay nested; undo writes
 * the boxes that were stored. A closed group keeps the size it opens to.
 */
export function boxesStep(envId: string, to: Record<string, GroupRect> = {}, drawn: (GroupRect & { id: string })[] = boxesOf(envId)) {
  const step: Record<"before" | "after", Record<string, GroupRect>> = { before: {}, after: {} };
  const rect = ({ x, y, w, h }: GroupRect): GroupRect => ({ x, y, w, h });
  for (const g of groupsOf(envId)) {
    const at = to[g.id] ?? drawn.find((d) => d.id === g.id);
    const n = at && g.folded ? { x: at.x, y: at.y, w: g.w, h: g.h } : at;
    if (!n || (n.x === g.x && n.y === g.y && n.w === g.w && n.h === g.h)) continue;
    step.before[g.id] = rect(g);
    step.after[g.id] = rect(n);
  }
  return step;
}

/** Cards and boxes, and where they go (or were). */
export interface Places {
  cards: Record<string, Pt>;
  groups: Record<string, GroupRect>;
}

/** Where the cards are, hidden ones too. */
function placesOf(envId: string, ids: Iterable<string>): Record<string, Pt> {
  const want = new Set(ids);
  const out: Record<string, Pt> = {};
  for (const r of view(envId)?.resources ?? []) if (want.has(r.id)) out[r.id] = r.position;
  for (const n of notesOf(envId)) if (want.has(n.id)) out[n.id] = { x: n.x, y: n.y };
  return out;
}

/** What is hidden in these groups, where it is. */
export function hiddenIn(envId: string, ids: Iterable<string>): { cards: Map<string, Pt>; groups: Map<string, Rect> } {
  const members = new Set([...ids].flatMap((id) => groupOf(envId, id)?.members ?? []));
  return {
    cards: new Map(Object.entries(placesOf(envId, members))),
    groups: new Map(groupsOf(envId).filter((g) => members.has(g.id)).map((g) => [g.id, { x: g.x, y: g.y, w: g.w, h: g.h }])),
  };
}

/** Closed groups take what is in them along. */
function withHidden(envId: string, to: Places): Places {
  const out: Places = { cards: { ...to.cards }, groups: { ...to.groups } };
  for (const [id, r] of Object.entries(to.groups)) {
    const g = groupOf(envId, id);
    if (!g?.folded) continue;
    const [dx, dy] = [r.x - g.x, r.y - g.y];
    const h = hiddenIn(envId, [id]);
    for (const [c, p] of h.cards) out.cards[c] = { x: p.x + dx, y: p.y + dy };
    for (const [c, q] of h.groups) out.groups[c] = { ...q, x: q.x + dx, y: q.y + dy };
  }
  return out;
}

/** What has to move when the closed group `id` opens to its size, or goes and leaves its cards. */
function makeRoom(envId: string, g: Group): { before: Places; after: Places } {
  const pad = getSetting("ui.canvas.group.padding");
  const grid = getSetting("ui.canvas.grid_gap");
  const room = roomFor(g.id, g, canvasHandle.get()?.cards() ?? [], boxesOf(envId), { gap: grid, snap: getSetting("ui.canvas.snap") ? grid : 1, pad, header: getSetting("ui.canvas.group.header_height") });
  const sized: Places = { cards: room.cards, groups: {} };
  for (const [id, r] of Object.entries(room.groups)) {
    const o = groupOf(envId, id)!;
    sized.groups[id] = o.folded ? { x: r.x, y: r.y, w: o.w, h: o.h } : r;
  }
  const after = withHidden(envId, sized);
  const groups = Object.fromEntries(groupsOf(envId).filter((o) => after.groups[o.id]).map((o) => [o.id, { x: o.x, y: o.y, w: o.w, h: o.h }]));
  return { before: { cards: placesOf(envId, Object.keys(after.cards)), groups }, after };
}

const put = (envId: string, p: Places) => {
  moveGroups(envId, p.groups);
  if (Object.keys(p.cards).length) canvasHandle.get()?.moveCards(p.cards);
};

/** Changes a group and moves things with it, as one undo step. */
function step(envId: string, id: string, label: string, to: GroupPatch, back: GroupPatch, moved: { before: Places; after: Places }) {
  const go = (p: GroupPatch, places: Places) => {
    put(envId, places);
    return saveGroup(envId, id, p);
  };
  void go(to, moved.after);
  pushUndo({ label, undo: () => go(back, moved.before), redo: () => go(to, moved.after) });
}

const NOTHING: { before: Places; after: Places } = { before: { cards: {}, groups: {} }, after: { cards: {}, groups: {} } };

export function closeGroup(envId: string, id: string) {
  const g = groupOf(envId, id);
  const b = boxesOf(envId).find((x) => x.id === id);
  if (!g || !b || g.folded) return;
  const members = [...b.contents.cards, ...b.contents.groups, ...b.contents.groups.flatMap((o) => groupOf(envId, o)?.members ?? [])];
  // It opens again to what is seen now, not to a box stored before its cards moved in it.
  step(envId, id, "Closed a group", { folded: true, members, x: b.x, y: b.y, w: b.w, h: b.h }, { folded: false, members: [], x: g.x, y: g.y, w: g.w, h: g.h }, NOTHING);
}

export function openGroup(envId: string, id: string) {
  const g = groupOf(envId, id);
  if (!g?.folded) return;
  step(envId, id, "Opened a group", { folded: false, members: [] }, { folded: true, members: g.members ?? [] }, makeRoom(envId, g));
}

/** Cards dropped on a closed group: in, at a free place, and the group opens that much larger. `before`: where they came from. */
export function putInClosed(envId: string, id: string, before: Record<string, Pt>) {
  const g = groupOf(envId, id);
  const h = canvasHandle.get();
  if (!g?.folded || !h) return;
  const pad = getSetting("ui.canvas.group.padding");
  const inside = hiddenIn(envId, [id]);
  const rects: Rect[] = [...[...inside.cards].map(([c, p]) => ({ ...p, ...h.size(c) })), ...inside.groups.values()];
  let box: Rect = { x: g.x, y: g.y, w: g.w, h: g.h };
  const after: Record<string, Pt> = {};
  for (const c of Object.keys(before)) {
    const at = freeSpot(box, rects, h.size(c), pad, getSetting("ui.canvas.group.header_height"));
    rects.push(at);
    after[c] = { x: at.x, y: at.y };
    box = { ...box, w: Math.max(box.w, at.x + at.w + pad - box.x), h: Math.max(box.h, at.y + at.h + pad - box.y) };
  }
  const n = Object.keys(before).length;
  step(
    envId,
    id,
    n === 1 ? "Moved a card into a group" : `Moved ${n} cards into a group`,
    { members: [...(g.members ?? []), ...Object.keys(before)], w: box.w, h: box.h },
    { members: g.members ?? [], w: g.w, h: g.h },
    { before: { cards: before, groups: {} }, after: { cards: after, groups: {} } },
  );
}

/** Deletes the box of a group. What a closed one held comes back where it was, and what stands there moves aside. */
export function dissolve(envId: string, id: string, label?: string) {
  const g = groupOf(envId, id);
  if (!g?.folded) return deleteGroup(envId, id, label);
  const moved = makeRoom(envId, g);
  put(envId, moved.after);
  return deleteGroup(envId, id, label, { undo: () => put(envId, moved.before), redo: () => put(envId, moved.after) });
}
