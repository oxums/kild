// The static site screens' own settings (core/static/settings_ui.go). Read
// through here so they work before `bun run gen:settings` has added them to
// defs.gen.ts: the resolved value, else the def's default, else the default
// below (the same as the Go declaration).
import { resolvedSetting, settingDef, useResolvedSetting, useSettingDef } from "@/settings/store";

export const STATIC_DEFAULTS = {
  "ui.static.upload.concurrency": 6,
  "ui.static.upload.retries": 4,
  "ui.static.upload.backoff": 500,
  "ui.static.upload.backoff_max": 10_000,
  "ui.static.hash.concurrency": 4,
  "ui.static.time_refresh": 30_000,
  "ui.static.rules_open": true,
  "ui.static.files.row_height": 30,
} as const;

export type StaticKey = keyof typeof STATIC_DEFAULTS;
type Value<K extends StaticKey> = (typeof STATIC_DEFAULTS)[K] extends boolean ? boolean : number;

const pick = <K extends StaticKey>(k: K, resolved: unknown, def: unknown): Value<K> => {
  const want = typeof STATIC_DEFAULTS[k];
  if (typeof resolved === want) return resolved as Value<K>;
  if (typeof def === want) return def as Value<K>;
  return STATIC_DEFAULTS[k] as Value<K>;
};

/** Outside render (event handlers, the uploader). */
export const staticSetting = <K extends StaticKey>(k: K): Value<K> => pick(k, resolvedSetting(k)?.value, settingDef(k)?.default);

/** In render: re-renders when the value or the defs change. */
export function useStaticSetting<K extends StaticKey>(k: K): Value<K> {
  const r = useResolvedSetting(k);
  const d = useSettingDef(k);
  return pick(k, r?.value, d?.default);
}
