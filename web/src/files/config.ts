// Every tunable of the file browser in one place. The size limits come from
// the server (files.max_*_bytes, on each listing's target); these are the
// client's own. Each reads its ui.* setting once the server declares it
// (core/config, then `bun run gen:settings`) and falls back to the default
// here until then, like src/buckets/config.ts.
import { useSyncExternalStore } from "react";
import { resolvedSetting, settingDef, subscribeSetting } from "@/settings/store";

/** key → [default, description]: also the list of settings to declare in Go. */
export const fileSettings = {
  "ui.files.row_height": [32, "Height of one row in the file browser (px)."],
  "ui.files.upload_chunk_bytes": [8 * 2 ** 20, "Uploads go up in chunks of this many bytes; a dropped connection resumes from the last chunk the server confirmed."],
  "ui.files.upload_concurrency": [3, "How many files the file browser uploads at the same time."],
  "ui.files.filter_debounce": [100, "How long the file filter waits after you stop typing (ms)."],
  "ui.files.show_hidden": [false, "Show dot files (.env, .git) in the file browser by default."],
  "ui.files.typed_delete_threshold": [20, "Deleting more items than this at once, or any folder with its contents, asks you to type its name."],
} as const;

export type FileSettingKey = keyof typeof fileSettings;
type ValueOf<K extends FileSettingKey> = (typeof fileSettings)[K][0] extends number ? number : (typeof fileSettings)[K][0] extends boolean ? boolean : string;

export function fileSetting<K extends FileSettingKey>(key: K): ValueOf<K> {
  const r = resolvedSetting(key);
  if (r && r.value !== undefined && r.value !== null) return r.value as ValueOf<K>;
  return (settingDef(key)?.default ?? fileSettings[key][0]) as ValueOf<K>;
}

export function useFileSetting<K extends FileSettingKey>(key: K): ValueOf<K> {
  return useSyncExternalStore(
    (f) => subscribeSetting(key, f),
    () => fileSetting(key),
  );
}
