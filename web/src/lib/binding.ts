// Key bindings stored as settings ("mod+shift+z", "alt+1", "" = unbound), so
// every shortcut the owner wants configurable is a plain ui.* string setting.
// An Action reads its binding live with a getter:
//   { get shortcut() { return bindingOf("ui.shortcuts.undo"); } }
import type { SettingKey } from "@/settings/defs.gen";
import { getSetting } from "@/settings/store";

/** "mod+shift+z" → ["mod", "shift", "z"]; empty or blank → undefined (unbound). */
export function parseBinding(s: string): string[] | undefined {
  const keys = s
    .toLowerCase()
    .split("+")
    .map((k) => k.trim())
    .filter(Boolean);
  // "mod++" (the plus key) splits into an empty tail; keep it as "+".
  if (s.trim().endsWith("++")) keys.push("+");
  return keys.length ? keys : undefined;
}

/** The current binding of a string setting, parsed. In render pass `get` from useSettingReader. */
export function bindingOf(key: SettingKey, get: typeof getSetting = getSetting): string[] | undefined {
  const v = get(key);
  return typeof v === "string" ? parseBinding(v) : undefined;
}
