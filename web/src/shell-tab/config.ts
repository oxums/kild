// Every tunable of the Shell tab in one place. Each reads its ui.* setting
// once the server declares it (core/config, then `bun run gen:settings`) and
// falls back to the default here until then (the buckets/config.ts pattern),
// so nothing is hard-coded and nothing breaks before the setting exists.
import { useSyncExternalStore } from "react";
import { resolvedSetting, settingDef, subscribeSetting } from "@/settings/store";

/** key → [default, description]: also the list of settings to declare in Go (core/config/ui.go). */
export const terminalSettings = {
  "ui.terminal.font_size": [13, "Font size of the web terminal (px)."],
  "ui.terminal.line_height": [1.3, "Line height of the web terminal, as a multiple of the font size."],
  "ui.terminal.scrollback": [5000, "Lines of output the web terminal keeps to scroll back through and search."],
  "ui.terminal.cursor_blink": [true, "The cursor blinks in the web terminal."],
  "ui.terminal.renderer": ["dom", "How the web terminal draws: dom (native selection, find and screen readers) or webgl (faster for heavy output; falls back to dom)."],
  "ui.terminal.ping_interval": [25000, "How often the open terminal socket is pinged so proxies don't drop it while idle (ms). 0: never."],
  "ui.terminal.reconnect_delays": ["250, 500, 1000, 2000, 4000", "Waits between reconnect attempts after the terminal socket drops (ms, comma separated; the last repeats). Each gets up to 20% jitter."],
  "ui.terminal.reconnect_window": [110000, "How long the terminal keeps reconnecting before it gives up (ms). Keep it under the server's terminal.reconnect_grace, after which the session is gone."],
  "ui.terminal.copy_on_select": [false, "Selecting text in the terminal copies it at once, like many Linux terminals."],
  "ui.terminal.sessions_refresh": [15000, "How often the list of your open shell sessions refreshes while it is shown (ms)."],
} as const;

export type TerminalSettingKey = keyof typeof terminalSettings;
type Default<K extends TerminalSettingKey> = (typeof terminalSettings)[K][0];
type ValueOf<K extends TerminalSettingKey> = Default<K> extends number ? number : Default<K> extends boolean ? boolean : string;

export function terminalSetting<K extends TerminalSettingKey>(key: K): ValueOf<K> {
  const r = resolvedSetting(key);
  if (r && r.value !== undefined && r.value !== null) return r.value as ValueOf<K>;
  const d = settingDef(key)?.default;
  return (d ?? terminalSettings[key][0]) as ValueOf<K>;
}

export function useTerminalSetting<K extends TerminalSettingKey>(key: K): ValueOf<K> {
  return useSyncExternalStore(
    (f) => subscribeSetting(key, f),
    () => terminalSetting(key),
  );
}

/** "250, 500, 1000" → [250, 500, 1000]; junk entries are dropped, an empty list falls back to one second. */
export function parseDelays(s: string): number[] {
  const out = s
    .split(",")
    .map((x) => x.trim())
    .filter(Boolean)
    .map(Number)
    .filter((n) => Number.isFinite(n) && n >= 0);
  return out.length ? out : [1000];
}
