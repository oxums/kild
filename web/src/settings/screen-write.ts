// Writing settings: applied locally at once (live preview), saved to the
// server, rolled back with a toast if the server refuses. Yours by default;
// at the instance or a project/environment scope when the Settings screen
// edits there (settings/links.ts targetOf).
import { api, ApiError } from "@/api/api";
import { confirmDeletes } from "@/ui/confirm-deletes";
import { toast } from "@/ui/toast";
import { targetOf, type ScopeRef } from "./links";
import { hearResolved, holdEdit, putResolved, releaseEdit, resolvedSetting, settingDef } from "./store";

const YOU: ScopeRef = { scope: "user" };

/** Yours when the setting may be set per user, else the instance's (update.channel, server-wide keys). */
function mine(key: string): ScopeRef {
  const def = settingDef(key);
  return def ? targetOf(def, undefined) : YOU;
}

function why(e: unknown) {
  if (e instanceof ApiError) return e.detail ?? e.message;
  return e instanceof Error ? e.message : String(e);
}

/** Your own override wins over the instance's: a change at the instance then doesn't change what you see. */
function shadowed(key: string, ref: ScopeRef, prev = resolvedSetting(key)) {
  return ref.scope === "instance" && prev?.source === "override" && prev.ref?.scope === "user";
}

// One request at a time for a key: they arrive in the order they were made.
const sending = new Map<string, Promise<unknown>>();

async function inTurn<T>(key: string, send: () => Promise<T>): Promise<T> {
  const before = sending.get(key);
  const mine = before ? before.then(send, send) : send();
  sending.set(key, mine);
  try {
    return await mine;
  } finally {
    if (sending.get(key) === mine) sending.delete(key);
  }
}

/** Shows value at once without saving (debounced callers save later). */
export function previewSetting(key: string, value: unknown, ref: ScopeRef = mine(key)) {
  if (!shadowed(key, ref)) putResolved({ key, value, source: "override", ref });
}

export async function writeSetting(key: string, value: unknown, prev = resolvedSetting(key), ref: ScopeRef = mine(key), confirmed = false): Promise<boolean> {
  const hidden = shadowed(key, ref, prev);
  holdEdit(key, prev);
  previewSetting(key, value, ref);
  try {
    const r = await inTurn(key, () => confirmDeletes((yes) => api.setSetting(key, value, ref, confirmed || yes)));
    if (!r) return false;
    if (!hidden) hearResolved(r);
    if (r.warning) toast({ title: "Saved. Some services move later", description: r.warning, tone: "info", duration: Infinity });
    return true;
  } catch (e) {
    toast({ title: "Couldn't save the setting", description: why(e), tone: "danger" });
    return false;
  } finally {
    releaseEdit(key);
  }
}

export async function resetSetting(key: string, ref: ScopeRef = mine(key)): Promise<boolean> {
  const prev = resolvedSetting(key);
  const hidden = shadowed(key, ref, prev);
  holdEdit(key, prev);
  if (!hidden) putResolved({ key, source: "default" });
  try {
    const r = await inTurn(key, () => confirmDeletes((yes) => api.resetSetting(key, ref, yes)));
    if (!r) return false;
    if (!hidden) hearResolved(r);
    if (r.warning) toast({ title: "Saved. Some services move later", description: r.warning, tone: "info", duration: Infinity });
    return true;
  } catch (e) {
    toast({ title: "Couldn't reset the setting", description: why(e), tone: "danger" });
    return false;
  } finally {
    releaseEdit(key);
  }
}
