// Which key-value dialog and which key's editor are open. Menus and the
// palette run outside React and may fire before the store's panel has mounted
// (the action selects the store first), so this is state, not a one-shot
// signal: the panel shows them once it renders for that store. The editor is
// its own slot, so Set expiry can open over it without closing it.
import { useSyncExternalStore } from "react";

export type KVDialog =
  | { kind: "new"; kvId: string; ns?: string; key?: string }
  | { kind: "import" | "clear" | "rotate"; kvId: string; ns?: string }
  | { kind: "expire"; kvId: string; ns: string; key: string; expiresAt?: string }
  | null;

export type KVEditor = { kvId: string; ns: string; key: string } | null;

let dialog: KVDialog = null;
let editor: KVEditor = null;
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((f) => f());

export function openKVDialog(d: KVDialog) {
  dialog = d;
  emit();
}

export function openKVEditor(e: KVEditor) {
  editor = e;
  emit();
}

const subscribe = (f: () => void) => {
  listeners.add(f);
  return () => void listeners.delete(f);
};

/** The dialog open for this store, if any. */
export function useKVDialog(kvId: string): KVDialog {
  const d = useSyncExternalStore(subscribe, () => dialog);
  return d?.kvId === kvId ? d : null;
}

/** The key open in the editor for this store, if any. */
export function useKVEditor(kvId: string): KVEditor {
  const e = useSyncExternalStore(subscribe, () => editor);
  return e?.kvId === kvId ? e : null;
}
