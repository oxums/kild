// What the page shows that no query holds: a person's changes on their way, and
// the secret on screen. Outside React, so menus, toasts and the editor share it.
import { useSyncExternalStore } from "react";
import type { AutomationInput, AutomationSecret } from "./api";

function cell<T>(value: T) {
  const subs = new Set<() => void>();
  return {
    subscribe(f: () => void) {
      subs.add(f);
      return () => subs.delete(f);
    },
    get: () => value,
    set(next: T) {
      value = next;
      subs.forEach((f) => f());
    },
  };
}

interface Change {
  id: string;
  p: AutomationInput;
}
/** Changes the server has not answered yet, oldest first. */
const changes = cell<readonly Change[]>([]);
export const useChanges = () => useSyncExternalStore(changes.subscribe, changes.get);
/** Shows a change at once; the answer takes it away again. */
export function showChange(id: string, p: AutomationInput): () => void {
  const c = { id, p };
  changes.set([...changes.get(), c]);
  return () => changes.set(changes.get().filter((x) => x !== c));
}

export interface SecretsShown {
  /** The automation's name. */
  name: string;
  why: "created" | "replaced" | "shown";
  secrets: AutomationSecret[];
}
const secrets = cell<(SecretsShown & { open: boolean }) | null>(null);
export const useSecrets = () => useSyncExternalStore(secrets.subscribe, secrets.get);
/** The words stay while the dialog closes; the secrets are gone at once. */
export function closeSecrets() {
  const s = secrets.get();
  if (s) secrets.set({ ...s, open: false, secrets: s.secrets.map((x) => ({ ...x, secret: "" })) });
}

let visit: object | undefined;
/** The page of this project is there, until what this answers is called. */
export function visitSecrets(projectId: string) {
  const mine = (visit = { projectId });
  return () => {
    if (visit === mine) visit = undefined;
    secrets.set(null);
  };
}
/** Call it before asking for a secret: what it answers shows one only while the person is still on the page. */
export function secretsHere(): (s: SecretsShown) => boolean {
  const asked = visit;
  return (s) => {
    if (!asked || asked !== visit) return false;
    secrets.set({ ...s, open: true });
    return true;
  };
}
