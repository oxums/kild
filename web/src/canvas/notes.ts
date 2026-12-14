// Canvas notes on the client: the query cache, live events, optimistic edits
// and the small stores the note cards read (which note is being edited, which
// notes are selected). Notes share the canvas engine with service cards: their
// ids ("note_…") go into the engine's id list, so selection boxes, dragging,
// grouping with services, Tab order and the minimap work the same for both.
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef, useSyncExternalStore } from "react";
import { queryClient } from "@/app/queryClient";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { parseJsonBytes } from "@/live/frames";
import { pushUndo } from "@/lib/undo";
import { errText } from "@/traces/http";
import { getSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { notesApi, type Note, type NoteInput, type NotePatch, type NoteRect } from "./notes-api";

export const isNoteId = (id: string) => id.startsWith("note_");
export const nk = (envId: string) => ["notes", envId] as const;

export const notesQuery = (envId: string) => ({ queryKey: nk(envId), queryFn: () => notesApi.list(envId), staleTime: Infinity });
export const useNotes = (envId: string) => useQuery(notesQuery(envId));
export const useNote = (envId: string, id: string) => useQuery({ ...notesQuery(envId), select: (l: Note[]) => l.find((n) => n.id === id) });

export const notesOf = (envId: string) => queryClient.getQueryData<Note[]>(nk(envId)) ?? [];
export const noteOf = (envId: string, id: string) => notesOf(envId).find((n) => n.id === id);

function put(envId: string, n: Note) {
  queryClient.setQueryData<Note[]>(nk(envId), (l) => (l ? (l.some((x) => x.id === n.id) ? l.map((x) => (x.id === n.id ? n : x)) : [...l, n]) : l));
}
function drop(envId: string, id: string) {
  queryClient.setQueryData<Note[]>(nk(envId), (l) => l?.filter((x) => x.id !== id));
}
const fail = (title: string, e: unknown) => toast({ title, description: errText(e), tone: "danger" });

// ---- tiny stores: the note in edit mode, the selected notes ----

function cell<T>(init: T) {
  let v = init;
  const ls = new Set<() => void>();
  return {
    get: () => v,
    set: (next: T) => {
      if (next === v) return;
      v = next;
      ls.forEach((f) => f());
    },
    sub: (f: () => void) => {
      ls.add(f);
      return () => void ls.delete(f);
    },
  };
}

const editing = cell<string | null>(null);
export const startNoteEdit = (id: string | null) => editing.set(id);
export const editingNote = () => editing.get();
export const useEditingNote = () => useSyncExternalStore(editing.sub, editing.get);

const selected = cell<string[]>([]);
/** Set by the canvas from its selection: the notes in it (the app context keeps only resources). */
export const setSelectedNotes = (ids: string[]) => selected.set(ids.join() === selected.get().join() ? selected.get() : ids);
export const selectedNotes = () => selected.get();

// ---- live ----

/** Applies note.updated / note.deleted from env.<id>; a note being edited here keeps its local text. */
export function useNotesLive(envId: string) {
  // After a reconnect the socket may have missed events: take a fresh list.
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (status === "open" && was.current !== "open" && was.current !== "connecting") void queryClient.invalidateQueries({ queryKey: nk(envId) });
    was.current = status;
  }, [status, envId]);
  useTopic(`env.${envId}`, (ev) => {
    if (ev.kind === "note.deleted") return drop(envId, ev.id);
    if (ev.kind !== "note.updated" || ev.payload.case !== "json") return;
    const n = parseJsonBytes<Note>(ev.payload.value);
    const mine = editing.get() === n.id ? noteOf(envId, n.id) : undefined;
    put(envId, mine ? { ...n, text: mine.text } : n);
  });
}

// ---- operations ----

export async function addNote(envId: string, input: NoteInput, opts: { edit?: boolean } = {}): Promise<Note | undefined> {
  try {
    const n = await notesApi.create(envId, {
      w: getSetting("ui.canvas.note.width"),
      h: getSetting("ui.canvas.note.height"),
      color: getSetting("ui.canvas.note.color"),
      ...input,
    });
    put(envId, n);
    if (opts.edit) startNoteEdit(n.id);
    let id = n.id;
    pushUndo({
      label: "Added a note",
      undo: () => notesApi.remove(envId, id).then(() => drop(envId, id)),
      redo: () =>
        notesApi.create(envId, { x: n.x, y: n.y, w: n.w, h: n.h, color: n.color, text: noteOf(envId, id)?.text ?? n.text }).then((m) => {
          id = m.id;
          put(envId, m);
        }),
    });
    return n;
  } catch (e) {
    fail("Couldn't add the note", e);
  }
}

const textTimers = new Map<string, ReturnType<typeof setTimeout>>();

/** Edits a note optimistically. Text edits are saved after ui.canvas.save_delay of quiet typing. */
export function updateNote(envId: string, id: string, patch: NotePatch, opts: { debounce?: boolean } = {}) {
  const before = noteOf(envId, id);
  if (!before) return;
  put(envId, { ...before, ...patch });
  const send = () =>
    notesApi.update(envId, id, patch.text !== undefined ? { ...patch, text: noteOf(envId, id)?.text ?? patch.text } : patch).catch((e) => {
      put(envId, before);
      fail("Couldn't save the note", e);
    });
  clearTimeout(textTimers.get(id));
  if (!opts.debounce) return void send();
  textTimers.set(
    id,
    setTimeout(() => {
      textTimers.delete(id);
      void send();
    }, getSetting("ui.canvas.save_delay")),
  );
}

/** Saves any pending text edit now (on blur, on leaving the canvas). */
export function flushNoteText(envId: string, id: string) {
  const t = textTimers.get(id);
  if (!t) return;
  clearTimeout(t);
  textTimers.delete(id);
  const n = noteOf(envId, id);
  if (n) void notesApi.update(envId, id, { text: n.text }).catch((e) => fail("Couldn't save the note", e));
}

let moveTimer: ReturnType<typeof setTimeout> | undefined;
const pendingMoves = new Map<string, Map<string, NoteRect>>();

/** Moves (and resizes) notes optimistically; saved together after ui.canvas.save_delay, like node positions. */
export function moveNotes(envId: string, rects: Record<string, NoteRect>) {
  queryClient.setQueryData<Note[]>(nk(envId), (l) => l?.map((n) => (rects[n.id] ? { ...n, ...rects[n.id] } : n)));
  let m = pendingMoves.get(envId);
  if (!m) pendingMoves.set(envId, (m = new Map()));
  for (const [id, r] of Object.entries(rects)) m.set(id, { ...m.get(id), ...r });
  clearTimeout(moveTimer);
  moveTimer = setTimeout(flushNoteMoves, getSetting("ui.canvas.save_delay"));
}

export function flushNoteMoves() {
  clearTimeout(moveTimer);
  for (const [envId, m] of pendingMoves) {
    pendingMoves.delete(envId);
    notesApi.move(envId, Object.fromEntries(m)).catch((e) => {
      fail("Couldn't save where the notes are", e);
      void queryClient.invalidateQueries({ queryKey: nk(envId) });
    });
  }
}

/** Deletes notes. Notes with text are confirmed first; every delete can be undone. */
export async function deleteNotes(envId: string, ids: string[]) {
  const gone = ids.map((id) => noteOf(envId, id)).filter((n): n is Note => !!n);
  if (!gone.length) return;
  const written = gone.filter((n) => n.text.trim());
  if (written.length) {
    const first = written[0]!.text.trim().split("\n")[0]!.slice(0, 60);
    const ok = await confirm({
      title: gone.length === 1 ? "Delete this note?" : `Delete ${gone.length} notes?`,
      body: gone.length === 1 ? `“${first}” is removed from the canvas of every environment in this project. You can undo it right after.` : `${written.length} of them have text. They are removed from the canvas of every environment in this project. You can undo it right after.`,
      confirmLabel: "Delete",
      danger: true,
    });
    if (!ok) return;
  }
  for (const n of gone) drop(envId, n.id);
  if (editing.get() && ids.includes(editing.get()!)) startNoteEdit(null);
  const results = await Promise.allSettled(gone.map((n) => notesApi.remove(envId, n.id)));
  const failed = gone.filter((_, i) => results[i]!.status === "rejected");
  if (failed.length) {
    failed.forEach((n) => put(envId, n));
    return fail(failed.length === 1 ? "Couldn't delete the note" : `Couldn't delete ${failed.length} notes`, (results.find((r) => r.status === "rejected") as PromiseRejectedResult).reason);
  }
  const restore = () =>
    Promise.all(
      gone.map((n) =>
        notesApi.create(envId, { x: n.x, y: n.y, w: n.w, h: n.h, color: n.color, text: n.text }).then((m) => {
          put(envId, m);
          n.id = m.id; // a redo deletes the restored copy
        }),
      ),
    );
  toast({
    title: gone.length === 1 ? "Deleted the note" : `Deleted ${gone.length} notes`,
    tone: "neutral",
    undo: restore,
    redo: () => Promise.all(gone.map((n) => notesApi.remove(envId, n.id).then(() => drop(envId, n.id)))),
  });
}

/** A copy of each note, offset by ui.canvas.duplicate_offset. Returns the new ids. */
export async function duplicateNotes(envId: string, ids: string[]): Promise<string[]> {
  const d = getSetting("ui.canvas.duplicate_offset");
  const out: string[] = [];
  for (const id of ids) {
    const n = noteOf(envId, id);
    if (!n) continue;
    const m = await addNote(envId, { x: n.x + d, y: n.y + d, w: n.w, h: n.h, color: n.color, text: n.text });
    if (m) out.push(m.id);
  }
  return out;
}
