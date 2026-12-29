// Canvas groups on the client (D152): the query cache, live events, optimistic
// edits with undo, and the small stores the group boxes read (the selected
// group, the one a dragged card would land in, the one being renamed, the one
// whose icon picker is open). Membership is geometric (groups-geom.ts).
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef, useSyncExternalStore } from "react";
import { queryClient } from "@/app/queryClient";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { parseJsonBytes } from "@/live/frames";
import { pushUndo } from "@/lib/undo";
import { getSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { toast } from "@/ui/toast";
import { parsePresets } from "./brand";
import { canvasHandle } from "./handle";
import { evenBoxes } from "./groups-geom";
import { groupsApi, type Group, type GroupInput, type GroupPatch, type GroupRect } from "./groups-api";

export const gk = (envId: string) => ["canvas-groups", envId] as const;
export const groupsQuery = (envId: string) => ({ queryKey: gk(envId), queryFn: () => groupsApi.list(envId), staleTime: Infinity });
export const useGroups = (envId: string) => useQuery(groupsQuery(envId));
export const useGroup = (envId: string, id: string) => useQuery({ ...groupsQuery(envId), select: (l: Group[]) => l.find((g) => g.id === id) });

export const groupsOf = (envId: string) => queryClient.getQueryData<Group[]>(gk(envId)) ?? [];
/** The groups as they are drawn, with even margins (ui.canvas.group.hug). */
export const boxesOf = (envId: string) => evenBoxes(groupsOf(envId), canvasHandle.get()?.cards() ?? [], getSetting("ui.canvas.group.padding"), getSetting("ui.canvas.group.header_height"), getSetting("ui.canvas.group.hug"));
/**
 * What one step on the canvas writes: the boxes in `to`, and every other box as it is drawn (`drawn`:
 * before the step). What is seen is what is stored then, so nested groups stay nested; undo writes
 * the boxes that were stored.
 */
export function boxesStep(envId: string, to: Record<string, GroupRect> = {}, drawn: (GroupRect & { id: string })[] = boxesOf(envId)) {
  const step: Record<"before" | "after", Record<string, GroupRect>> = { before: {}, after: {} };
  const rect = ({ x, y, w, h }: GroupRect): GroupRect => ({ x, y, w, h });
  for (const g of groupsOf(envId)) {
    const n = to[g.id] ?? drawn.find((d) => d.id === g.id);
    if (!n || (n.x === g.x && n.y === g.y && n.w === g.w && n.h === g.h)) continue;
    step.before[g.id] = rect(g);
    step.after[g.id] = rect(n);
  }
  return step;
}
export const groupOf = (envId: string, id: string) => groupsOf(envId).find((g) => g.id === id);

function put(envId: string, g: Group) {
  queryClient.setQueryData<Group[]>(gk(envId), (l) => (l ? (l.some((x) => x.id === g.id) ? l.map((x) => (x.id === g.id ? g : x)) : [...l, g]) : l));
}
function drop(envId: string, id: string) {
  queryClient.setQueryData<Group[]>(gk(envId), (l) => l?.filter((x) => x.id !== id));
}
const fail = (title: string, e: unknown) => toast({ title, description: errText(e), tone: "danger" });

/** The palette (ui.canvas.group.colors) as name and #hex. */
export const groupPalette = () => parsePresets(getSetting("ui.canvas.group.colors"));
/** A group's colour: its own, else the palette's first. */
export const colorOf = (g: Pick<Group, "color"> | undefined, palette = groupPalette()) => g?.color || palette[0]?.color || "#6E8BFF";

// ---- tiny stores ----

function cell<T>(init: T) {
  let v = init;
  const ls = new Set<() => void>();
  const sub = (f: () => void) => {
    ls.add(f);
    return () => void ls.delete(f);
  };
  return {
    get: () => v,
    set: (next: T) => {
      if (next === v) return;
      v = next;
      ls.forEach((f) => f());
    },
    use: () => useSyncExternalStore(sub, () => v),
  };
}

/** The group last clicked: the palette's group actions act on it. Cleared when cards are selected. */
export const selectedGroup = cell<string | null>(null);
/** The group a dragged card would land in, lit while the drag is over it. */
export const dropGroup = cell<string | null>(null);
/** The group whose title is being edited. */
export const renamingGroup = cell<string | null>(null);
/** The group whose icon picker is open. */
export const iconGroup = cell<string | null>(null);

// ---- live ----

/** Applies group.updated / group.deleted from env.<id>; refetches after a reconnect. */
export function useGroupsLive(envId: string) {
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (status === "open" && was.current !== "open" && was.current !== "connecting") void queryClient.invalidateQueries({ queryKey: gk(envId) });
    was.current = status;
  }, [status, envId]);
  useTopic(`env.${envId}`, (ev) => {
    if (ev.kind === "group.deleted") return drop(envId, ev.id);
    if (ev.kind !== "group.updated" || ev.payload.case !== "json") return;
    const g = parseJsonBytes<Group>(ev.payload.value);
    // A box being moved here keeps its local place until its own save lands.
    if (pending.get(envId)?.has(g.id)) return;
    put(envId, g);
  });
}

// ---- operations ----

const inputOf = (g: Group): GroupInput => ({ x: g.x, y: g.y, w: g.w, h: g.h, title: g.title, icon: g.icon?.kind ? g.icon : undefined, color: g.color });

/** Adds a group (one undo step). `rename` opens its title for typing. */
export async function addGroup(envId: string, input: GroupInput, opts: { rename?: boolean } = {}): Promise<Group | undefined> {
  try {
    const g = await groupsApi.create(envId, { color: groupPalette()[0]?.color, ...input });
    put(envId, g);
    selectedGroup.set(g.id);
    if (opts.rename) renamingGroup.set(g.id);
    let id = g.id;
    pushUndo({
      label: "Added a group",
      undo: () => groupsApi.remove(envId, id).then(() => drop(envId, id)),
      redo: () =>
        groupsApi.create(envId, inputOf(groupOf(envId, id) ?? g)).then((m) => {
          id = m.id;
          put(envId, m);
        }),
    });
    return g;
  } catch (e) {
    fail("Couldn't add the group", e);
  }
}

/** Edits a group optimistically, as one undo step labelled `label`. */
export function updateGroup(envId: string, id: string, patch: GroupPatch, label = "Edited a group") {
  const before = groupOf(envId, id);
  if (!before) return;
  const back: GroupPatch = {};
  for (const k of Object.keys(patch) as (keyof GroupPatch)[]) (back as Record<string, unknown>)[k] = k === "icon" ? (before.icon?.kind ? before.icon : {}) : before[k] ?? "";
  const apply = (p: GroupPatch, prev: Group) => {
    const cur = groupOf(envId, id);
    if (!cur) return Promise.resolve();
    put(envId, { ...cur, ...p, icon: p.icon && !p.icon.kind ? undefined : (p.icon as Group["icon"]) ?? cur.icon });
    return groupsApi.update(envId, id, p).then(
      (g) => put(envId, g),
      (e) => {
        put(envId, prev);
        fail("Couldn't save the group", e);
      },
    );
  };
  void apply(patch, before);
  pushUndo({ label, undo: () => apply(back, groupOf(envId, id) ?? before), redo: () => apply(patch, groupOf(envId, id) ?? before) });
}

let moveTimer: ReturnType<typeof setTimeout> | undefined;
const pending = new Map<string, Map<string, GroupRect>>();

/** Moves (and resizes) groups optimistically; saved together after ui.canvas.save_delay, like node positions. */
export function moveGroups(envId: string, rects: Record<string, GroupRect>) {
  if (!Object.keys(rects).length) return;
  queryClient.setQueryData<Group[]>(gk(envId), (l) => l?.map((g) => (rects[g.id] ? { ...g, ...rects[g.id] } : g)));
  const m = new Map(pending.get(envId)); // a copy: a save on its way must not count this change as sent
  pending.set(envId, m);
  for (const [id, r] of Object.entries(rects)) m.set(id, { ...m.get(id), ...r });
  clearTimeout(moveTimer);
  moveTimer = setTimeout(flushGroupMoves, getSetting("ui.canvas.save_delay"));
}

export function flushGroupMoves() {
  clearTimeout(moveTimer);
  for (const [envId, m] of pending) {
    const rects = Object.fromEntries(m);
    groupsApi.move(envId, rects).then(
      () => pending.get(envId) === m && pending.delete(envId),
      (e) => {
        if (pending.get(envId) === m) pending.delete(envId);
        fail("Couldn't save where the groups are", e);
        void queryClient.invalidateQueries({ queryKey: gk(envId) });
      },
    );
  }
}

/** Deletes a group's box; its cards stay. Undo from the toast or ⌘Z. */
export async function deleteGroup(envId: string, id: string, label = "Deleted the group") {
  const g = groupOf(envId, id);
  if (!g) return;
  drop(envId, id);
  if (selectedGroup.get() === id) selectedGroup.set(null);
  try {
    await groupsApi.remove(envId, id);
  } catch (e) {
    put(envId, g);
    return fail("Couldn't delete the group", e);
  }
  const restore = () =>
    groupsApi.create(envId, inputOf(g)).then((m) => {
      put(envId, m);
      g.id = m.id; // a redo deletes the restored copy
    });
  toast({ title: label, description: g.title ? `“${g.title}”: its cards stay where they are.` : undefined, tone: "neutral", undo: restore, redo: () => groupsApi.remove(envId, g.id).then(() => drop(envId, g.id)) });
}
