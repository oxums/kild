// What is typed and not sent, by task: it stays when another task is opened,
// and in this tab also over a reload.
import { useSyncExternalStore } from "react";

const typed = new Map<string, string>();
const listeners = new Set<() => void>();
const key = (id: string) => `kild.coding.draft.${id}`;

export function draftOf(id: string): string {
  let d = typed.get(id);
  if (d === undefined) {
    try {
      d = sessionStorage.getItem(key(id)) ?? "";
    } catch {
      d = ""; // no storage here: this page alone remembers it
    }
    typed.set(id, d);
  }
  return d;
}

export function setDraft(id: string, text: string) {
  typed.set(id, text);
  try {
    if (text) sessionStorage.setItem(key(id), text);
    else sessionStorage.removeItem(key(id));
  } catch {
    // full or forbidden: as above
  }
  listeners.forEach((f) => f());
}

export const useDraft = (id: string) =>
  useSyncExternalStore(
    (f) => {
      listeners.add(f);
      return () => listeners.delete(f);
    },
    () => draftOf(id),
  );

/** The id of the message field of the open task. */
export const FIELD = "coding-message";

const field = () => document.getElementById(FIELD) as HTMLTextAreaElement | null;

/** Back to the message field, from a button that goes away when it was pressed: the focus would go with it, and letters be shortcuts. */
export const toField = () => field()?.focus();

/** Puts text into a task's field, on a line before what is there already, and the caret at its end. */
export function compose(id: string, text: string) {
  const is = draftOf(id);
  setDraft(id, is.trim() ? `${text.replace(/\n?$/, "\n")}${is}` : text);
  requestAnimationFrame(() => {
    const el = field();
    el?.focus();
    el?.setSelectionRange(el.value.length, el.value.length);
  });
}
