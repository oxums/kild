// One global undo stack (⌘Z / ⇧⌘Z). Anything undoable registers here: toasts
// with an Undo button do it automatically (ui/toast.tsx), the canvas pushes
// node moves. Entries expire with the stack depth (ui.undo.depth), not time.
import { getSetting } from "@/settings/store";

export interface UndoEntry {
  /** Past tense, for the "Undid …" feedback: "Moved 2 services". */
  label: string;
  undo(): void | Promise<unknown>;
  /** Present when the action can be redone. */
  redo?(): void | Promise<unknown>;
  /** Called when the entry is undone or redone from the keyboard (e.g. to dismiss its toast). */
  onUse?(): void;
}

let past: UndoEntry[] = [];
let future: UndoEntry[] = [];
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((f) => f());

export function pushUndo(e: UndoEntry) {
  past.push(e);
  const depth = Math.max(1, getSetting("ui.undo.depth"));
  if (past.length > depth) past = past.slice(-depth);
  future = [];
  emit();
}

/** Drop an entry (its toast's Undo was clicked, so it is no longer pending). */
export function forgetUndo(e: UndoEntry) {
  past = past.filter((x) => x !== e);
  future = future.filter((x) => x !== e);
  emit();
}

export const canUndo = () => past.length > 0;
export const canRedo = () => future.length > 0;
export const peekUndo = () => past.at(-1);
export const peekRedo = () => future.at(-1);

/** Undo the newest entry. Resolves to it, or undefined when there was nothing to undo. */
export async function undo(): Promise<UndoEntry | undefined> {
  const e = past.pop();
  if (!e) return undefined;
  if (e.redo) future.push(e);
  emit();
  e.onUse?.();
  try {
    await e.undo();
  } catch (err) {
    // Failed: it is still undoable.
    future = future.filter((x) => x !== e);
    past.push(e);
    emit();
    throw err;
  }
  return e;
}

export async function redo(): Promise<UndoEntry | undefined> {
  const e = future.pop();
  if (!e?.redo) return undefined;
  past.push(e);
  emit();
  e.onUse?.();
  try {
    await e.redo();
  } catch (err) {
    past = past.filter((x) => x !== e);
    future.push(e);
    emit();
    throw err;
  }
  return e;
}

export function subscribeUndo(f: () => void) {
  listeners.add(f);
  return () => void listeners.delete(f);
}

/** Tests only. */
export function resetUndo() {
  past = [];
  future = [];
  emit();
}
