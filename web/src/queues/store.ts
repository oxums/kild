// Which queue dialog is open. Menus and the palette run outside React and may
// fire before the queue's panel has mounted (the action selects the queue
// first), so this is state, not a one-shot signal: the panel shows the dialog
// once it renders for that queue.
import { useSyncExternalStore } from "react";

export type QueueDialog = { kind: "send" | "purge" | "rotate"; queueId: string } | null;

let current: QueueDialog = null;
const listeners = new Set<() => void>();

export function openQueueDialog(d: QueueDialog) {
  current = d;
  listeners.forEach((f) => f());
}

const subscribe = (f: () => void) => {
  listeners.add(f);
  return () => void listeners.delete(f);
};

/** The dialog open for this queue, if any. */
export function useQueueDialog(queueId: string): QueueDialog {
  const d = useSyncExternalStore(subscribe, () => current);
  return d?.queueId === queueId ? d : null;
}
