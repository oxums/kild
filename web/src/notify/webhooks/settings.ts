// The screen's settings (core/config/ui_webhooks.go). Read through here so a
// missing generated definition falls back to the server's default.
import { getSetting, useSetting } from "@/settings/store";
import type { SettingKey } from "@/settings/defs.gen";

const DEFAULTS = {
  "ui.webhooks.health_dots": 20,
  "ui.webhooks.page_size": 50,
  "ui.webhooks.resend_presets": "1h, 6h, 24h, 72h, 168h",
  "ui.webhooks.mock_interval": 20_000,
} as const;

type Key = keyof typeof DEFAULTS;
type Val<K extends Key> = (typeof DEFAULTS)[K] extends number ? number : string;

export function hookSetting<K extends Key>(k: K): Val<K> {
  return ((getSetting(k as unknown as SettingKey) as unknown) ?? DEFAULTS[k]) as Val<K>;
}

export function useHookSetting<K extends Key>(k: K): Val<K> {
  return ((useSetting(k as unknown as SettingKey) as unknown) ?? DEFAULTS[k]) as Val<K>;
}
