// Canvas groups on the client (D152): the query cache, live events, optimistic
// edits with undo, and the small stores the group boxes read (the selected
// group, the one a dragged card would land in, the one being renamed, the one
// whose icon picker is open). Membership is geometric (groups-geom.ts).
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef, useSyncExternalStore } from "react";
import { queryClient } from "@/app/queryClient";
import { qk } from "@/api/queries";
import { ApiError } from "@/api/api";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { parseJsonBytes } from "@/live/frames";
import { pushUndo } from "@/lib/undo";
import { getSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { toast } from "@/ui/toast";
import { parsePresets } from "./brand";
import { flushPositions } from "./ops";
import { groupsApi, type Group, type GroupInput, type GroupPatch, type GroupRect } from "./groups-api";

export const gk = (envId: string) => ["canvas-groups", envId] as const;
export const groupsQuery = (envId: string) => ({ queryKey: gk(envId), queryFn: () => groupsApi.list(envId), staleTime: Infinity });
export const useGroups = (envId: string) => useQuery(groupsQuery(envId));
export const useGroup = (envId: string, id: string) => useQuery({ ...groupsQuery(envId), select: (l: Group[]) => l.find((g) => g.id === id) });

export const groupsOf = (envId: string) => queryClient.getQueryData<Group[]>(gk(envId)) ?? [];
export const groupOf = (envId: string, id: string) => groupsOf(envId).find((g) => g.id === idNow(id));

/** A group that was deleted and brought back has a new id. Undo steps from before still name the old one. */
const heirs = new Map<string, string>();
function idNow(id: string): string {
  for (let next = heirs.get(id); next; next = heirs.get(next)) id = next;
  return id;
}

function put(envId: string, g: Group) {
  queryClient.setQueryData<Group[]>(gk(envId), (l) => (l ? (l.some((x) => x.id === g.id) ? l.map((x) => (x.id === g.id ? g : x)) : [...l, g]) : l));
}
function drop(envId: string, id: string) {
  queryClient.setQueryData<Group[]>(gk(envId), (l) => l?.filter((x) => x.id !== id));
  pending.get(envId)?.delete(id); // one id that is gone fails the move of all of them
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
    if (ev.kind === "group.deleted") {
      if (groupOf(envId, ev.id)?.folded) refreshPlaces(envId);
      return drop(envId, ev.id);
    }
    if (ev.kind !== "group.updated" || ev.payload.case !== "json") return;
    receive(envId, parseJsonBytes<Group>(ev.payload.value));
  });
}

/** Nothing says that cards moved but the environment itself. What waits here goes out first, or the answer would take it back. */
const refreshPlaces = (envId: string) => void flushPositions().then(() => queryClient.invalidateQueries({ queryKey: qk.env(envId) }));

/** A group as somebody saved it. What is on its way from here wins, and the rest is not missed. */
export function receive(envId: string, g: Group) {
  const own = saving.get(g.id);
  if (own) return void (own.there = newer(own.there, g));
  const waits = pending.get(envId)?.get(g.id);
  const was = groupOf(envId, g.id);
  put(envId, { ...g, ...waits });
  // Someone else opened it, closed it or carried it off: what is hidden in it went along, and cards in the way moved.
  if (!waits && (!!was?.folded !== !!g.folded || (g.folded && (was?.x !== g.x || was?.y !== g.y)))) refreshPlaces(envId);
}

// ---- operations ----

const inputOf = (g: Group): GroupInput => ({ x: g.x, y: g.y, w: g.w, h: g.h, title: g.title, icon: g.icon?.kind ? g.icon : undefined, color: g.color, ...(g.folded && { folded: true, members: g.members }) });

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
      undo: () => {
        id = idNow(id);
        return groupsApi.remove(envId, id).then(() => drop(envId, id));
      },
      redo: () =>
        groupsApi.create(envId, inputOf(groupOf(envId, id) ?? g)).then((m) => {
          heirs.set(id, m.id);
          id = m.id;
          put(envId, m);
        }),
    });
    return g;
  } catch (e) {
    fail("Couldn't add the group", e);
  }
}

/** Saves of a group that are on their way, one after the other. `there`: the group as the server has it, as far as we heard. */
const saving = new Map<string, { last: Promise<void>; there: Group }>();
const newer = (a: Group, b: Group) => ((b.updatedAt ?? "") >= (a.updatedAt ?? "") ? b : a);

/** Changes a group here at once and saves it. No undo step: see updateGroup and folding.ts. */
export function saveGroup(envId: string, id: string, p: GroupPatch): Promise<void> {
  const prev = groupOf(envId, id);
  if (!prev) return Promise.resolve();
  id = prev.id;
  if (p.members) p = { ...p, members: p.members.map(idNow) };
  const patched = (g: Group): Group => ({ ...g, ...p, icon: p.icon && !p.icon.kind ? undefined : (p.icon as Group["icon"]) ?? g.icon });
  put(envId, patched(prev));
  // A move that waits goes out later, and must not take this place back.
  const waits = pending.get(envId)?.get(id);
  if (waits) pending.get(envId)!.set(id, { x: p.x ?? waits.x, y: p.y ?? waits.y, w: p.w ?? waits.w, h: p.h ?? waits.h });
  const own = saving.get(id) ?? { last: Promise.resolve(), there: prev };
  saving.set(id, own);
  const mine: Promise<void> = own.last
    .then(flushPositions) // first: others read where the cards are when a group opens
    .then(() => groupsApi.update(envId, id, p))
    .then(
      (g) => void (own.there = newer(own.there, g)),
      (e) => {
        // Whoever may only look can still look into a closed group: it stays so for them alone.
        if (e instanceof ApiError && e.status === 403 && p.folded !== undefined) return void (own.there = patched(own.there));
        fail("Couldn't save the group", e);
      },
    )
    .then(() => {
      if (own.last !== mine) return;
      saving.delete(id);
      // Unless it was deleted meanwhile. A place that waits for its own save is newer than this answer.
      if (groupOf(envId, id)) put(envId, { ...own.there, ...pending.get(envId)?.get(id) });
    });
  own.last = mine;
  return mine;
}

/** Edits a group optimistically, as one undo step labelled `label`. */
export function updateGroup(envId: string, id: string, patch: GroupPatch, label = "Edited a group") {
  const before = groupOf(envId, id);
  if (!before) return;
  const back: GroupPatch = {};
  for (const k of Object.keys(patch) as (keyof GroupPatch)[]) (back as Record<string, unknown>)[k] = k === "icon" ? (before.icon?.kind ? before.icon : {}) : before[k] ?? "";
  void saveGroup(envId, id, patch);
  pushUndo({ label, undo: () => saveGroup(envId, id, back), redo: () => saveGroup(envId, id, patch) });
}

let moveTimer: ReturnType<typeof setTimeout> | undefined;
const pending = new Map<string, Map<string, GroupRect>>();

/** Moves (and resizes) groups optimistically; saved together after ui.canvas.save_delay, like node positions. */
export function moveGroups(envId: string, to: Record<string, GroupRect>) {
  const rects = Object.fromEntries(Object.entries(to).flatMap(([id, r]) => (groupOf(envId, id) ? [[idNow(id), r] as const] : [])));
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
  void flushPositions(); // the cards in them first
  for (const [envId, m] of pending) {
    if (!m.size) {
      pending.delete(envId);
      continue;
    }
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
export async function deleteGroup(envId: string, id: string, label = "Deleted the group", also?: { undo(): void; redo(): void }) {
  const g = groupOf(envId, id);
  if (!g) return;
  id = g.id;
  drop(envId, id);
  if (selectedGroup.get() === id) selectedGroup.set(null);
  try {
    await saving.get(id)?.last;
    await flushPositions(); // what it held comes back where there is room by then, for the others too
    await groupsApi.remove(envId, id);
  } catch (e) {
    put(envId, g);
    also?.undo();
    return fail("Couldn't delete the group", e);
  }
  const restore = () =>
    groupsApi.create(envId, inputOf(g)).then((m) => {
      put(envId, m);
      also?.undo();
      heirs.set(g.id, m.id);
      g.id = m.id; // a redo deletes the restored copy
    });
  toast({ title: label, description: g.title ? `“${g.title}”: its cards stay where they are.` : undefined, tone: "neutral", undo: restore, redo: () =>
      groupsApi.remove(envId, g.id).then(() => {
        drop(envId, g.id);
        also?.redo();
      }),
  });
}
