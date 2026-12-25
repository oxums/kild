// Writing settings: applied locally at once (live preview), saved to the
// server, rolled back with a toast if the server refuses. Yours by default;
// at the instance or a project/environment scope when the Settings screen
// edits there (settings/links.ts targetOf).
import { api, ApiError } from "@/api/api";
import { confirmDeletes } from "@/ui/confirm-deletes";
import { toast } from "@/ui/toast";
import { targetOf, type ScopeRef } from "./links";
import { putResolved, resolvedSetting, settingDef } from "./store";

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

function restore(key: string, prev: ReturnType<typeof resolvedSetting>) {
  putResolved(prev ?? { key, source: "default" });
}

/** Your own override wins over the instance's: a change at the instance then doesn't change what you see. */
function shadowed(key: string, ref: ScopeRef, prev = resolvedSetting(key)) {
  return ref.scope === "instance" && prev?.source === "override" && prev.ref?.scope === "user";
}

/** Shows value at once without saving (debounced callers save later). */
export function previewSetting(key: string, value: unknown, ref: ScopeRef = mine(key)) {
  if (!shadowed(key, ref)) putResolved({ key, value, source: "override", ref });
}

export async function writeSetting(key: string, value: unknown, prev = resolvedSetting(key), ref: ScopeRef = mine(key), confirmed = false): Promise<boolean> {
  const hidden = shadowed(key, ref, prev);
  previewSetting(key, value, ref);
  try {
    const r = await confirmDeletes((yes) => api.setSetting(key, value, ref, confirmed || yes));
    if (!r) {
      restore(key, prev);
      return false;
    }
    if (!hidden) putResolved(r);
    if (r.warning) toast({ title: "Saved. Some services move later", description: r.warning, tone: "info", duration: Infinity });
    return true;
  } catch (e) {
    restore(key, prev);
    toast({ title: "Couldn't save the setting", description: why(e), tone: "danger" });
    return false;
  }
}

export async function resetSetting(key: string, ref: ScopeRef = mine(key)): Promise<boolean> {
  const prev = resolvedSetting(key);
  const hidden = shadowed(key, ref, prev);
  if (!hidden) putResolved({ key, source: "default" });
  try {
    const r = await confirmDeletes((yes) => api.resetSetting(key, ref, yes));
    if (!r) {
      restore(key, prev);
      return false;
    }
    if (!hidden) putResolved(r);
    if (r.warning) toast({ title: "Saved. Some services move later", description: r.warning, tone: "info", duration: Infinity });
    return true;
  } catch (e) {
    restore(key, prev);
    toast({ title: "Couldn't reset the setting", description: why(e), tone: "danger" });
    return false;
  }
}
