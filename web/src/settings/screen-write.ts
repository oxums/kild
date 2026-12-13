// Writing user settings: applied locally at once (live preview), saved to the
// server, rolled back with a toast if the server refuses.
import { api, ApiError } from "@/api/api";
import { toast } from "@/ui/toast";
import { putResolved, resolvedSetting } from "./store";

function why(e: unknown) {
  if (e instanceof ApiError) return e.detail ?? e.message;
  return e instanceof Error ? e.message : String(e);
}

function restore(key: string, prev: ReturnType<typeof resolvedSetting>) {
  putResolved(prev ?? { key, source: "default" });
}

/** Sets a setting for the current user. `local` skips the server (debounced callers save later). */
export function previewSetting(key: string, value: unknown) {
  putResolved({ key, value, source: "override", ref: { scope: "user" } });
}

export async function writeSetting(key: string, value: unknown, prev = resolvedSetting(key)): Promise<boolean> {
  previewSetting(key, value);
  try {
    putResolved(await api.setSetting(key, value));
    return true;
  } catch (e) {
    restore(key, prev);
    toast({ title: "Couldn't save the setting", description: why(e), tone: "danger" });
    return false;
  }
}

export async function resetSetting(key: string): Promise<boolean> {
  const prev = resolvedSetting(key);
  putResolved({ key, source: "default" });
  try {
    putResolved(await api.resetSetting(key));
    return true;
  } catch (e) {
    restore(key, prev);
    toast({ title: "Couldn't reset the setting", description: why(e), tone: "danger" });
    return false;
  }
}
