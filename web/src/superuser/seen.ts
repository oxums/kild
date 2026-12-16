// Per-browser superuser card state, resource ids only, never values: the setup
// card was hidden (Settings › "Show superuser info" brings it back).
import { useSyncExternalStore } from "react";

function idSet(key: string) {
  const subs = new Set<() => void>();
  let ids: ReadonlySet<string> | null = null;
  const get = () => {
    if (ids) return ids;
    try {
      const v: unknown = JSON.parse(localStorage.getItem(key) ?? "[]");
      ids = new Set(Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : []);
    } catch {
      ids = new Set();
    }
    return ids;
  };
  const set = (id: string, on: boolean) => {
    if (get().has(id) === on) return;
    const next = new Set(get());
    if (on) next.add(id);
    else next.delete(id);
    ids = next;
    try {
      localStorage.setItem(key, JSON.stringify([...next]));
    } catch {
      // storage full or blocked: forgotten next visit, nothing else breaks
    }
    subs.forEach((f) => f());
  };
  const use = (id: string) =>
    useSyncExternalStore(
      (f) => {
        subs.add(f);
        return () => subs.delete(f);
      },
      () => get().has(id),
    );
  return { set, use };
}

const hidden = idSet("kild.superuser.hidden");

export const setSuperuserHidden = (resourceId: string, on: boolean) => hidden.set(resourceId, on);
export const useSuperuserHidden = (resourceId: string): boolean => hidden.use(resourceId);
