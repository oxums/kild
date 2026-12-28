// Every tunable of the machine screens in one place. Each reads its ui.* setting
// once the server declares it (core/config, then `bun run gen:settings`) and
// falls back to the default here until then (the shell-tab/config.ts pattern).
import { useSyncExternalStore } from "react";
import { resolvedSetting, settingDef, subscribeSetting } from "@/settings/store";

/** key → [default, description]: also the list of settings to declare in Go. */
export const vmSettings = {
  "ui.vm.refresh": [3000, "How often a machine is read again while it starts, stops or runs cloud-init (ms)."],
  "ui.vm.node_height": [22, "How much taller a machine's card is than a service's (px): room for its address."],
  "ui.vm.cpu_sizes": ["1, 2, 3, 4, 6, 8, 12, 16, 24, 32, 48, 64", "Processors the size slider of a new machine stops at."],
  "ui.vm.memory_sizes": ["0.5, 1, 2, 3, 4, 6, 8, 12, 16, 24, 32, 48, 64, 96, 128, 192, 256", "Memory the size slider of a new machine stops at (GiB)."],
  "ui.vm.disk_sizes": ["5, 10, 20, 30, 40, 60, 80, 100, 160, 250, 500, 1000, 2000, 4000, 8000", "Disk sizes the slider of a new machine stops at (GiB)."],
  "ui.vm_display.fit": [true, "Show a machine's screen as large as the window lets it; off: at its real size."],
  "ui.vm_display.resize": [true, "Ask the machine for a screen of the window's size."],
  "ui.vm_display.min_width": [1024, "It is never asked for a narrower screen (px)."],
  "ui.vm_display.min_height": [640, "It is never asked for a lower screen (px)."],
  "ui.vm_display.resize_delay": [400, "How long the window keeps its size before the machine is asked (ms)."],
  "ui.vm_display.bar_delay": [2500, "How long the bar over the screen stays when nothing points at it (ms); 0 keeps it."],
  "ui.vm_display.hidden_after": [60_000, "How long the screen stays connected in a tab that nobody sees (ms); 0: for ever."],
  "ui.vm_display.trackpad": [true, "A finger moves the pointer from where it stands, as on a trackpad."],
  "ui.vm_display.type_delay": [12, "Pause between the keys of pasted text (ms)."],
  "ui.vm_display.max_pixels": [64 * 2 ** 20, "All pictures a machine may keep in this browser at once (pixels)."],
  "ui.vm_display.retry": [1000, "The first pause before the screen is connected again (ms); it doubles up to 15 seconds."],
} as const;

type Key = keyof typeof vmSettings;
type ValueOf<K extends Key> = (typeof vmSettings)[K][0] extends number ? number : (typeof vmSettings)[K][0] extends boolean ? boolean : string;

export function vmSetting<K extends Key>(key: K): ValueOf<K> {
  return (resolvedSetting(key)?.value ?? settingDef(key)?.default ?? vmSettings[key][0]) as ValueOf<K>;
}

export function useVmSetting<K extends Key>(key: K): ValueOf<K> {
  return useSyncExternalStore(
    (f) => subscribeSetting(key, f),
    () => vmSetting(key),
  );
}

/** "0.5, 1, 2" → [0.5, 1, 2], sorted; junk entries are dropped. */
export const stopsOf = (s: string) =>
  s
    .split(",")
    .map((x) => Number(x.trim()))
    .filter((n) => Number.isFinite(n) && n > 0)
    .sort((a, b) => a - b);
