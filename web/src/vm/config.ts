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
} as const;

type Key = keyof typeof vmSettings;
type ValueOf<K extends Key> = (typeof vmSettings)[K][0] extends number ? number : string;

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
