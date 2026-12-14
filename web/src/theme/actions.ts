// Theme actions (theme.*): the palette lists them, menus render them through
// themeMenu(), and Settings writes the same ui.theme.mode setting.
import { Contrast, Monitor, Moon, Palette, Sun } from "lucide-react";
import { actionItem, registerActions, type Action } from "@/actions/registry";
import { writeSetting } from "@/settings/screen-write";
import { getSetting } from "@/settings/store";
import type { MenuEntry } from "@/ui/menu-types";
import { nextTheme, THEME_LABELS, type ThemeMode } from "./theme";

const icons = { system: Monitor, dark: Moon, light: Sun, hc: Contrast } as const;
const modes: ThemeMode[] = ["system", "dark", "light", "hc"];

/** Switch theme (Settings, palette, menus). Saved per user; the reveal starts at the pointer. */
export const setThemeMode = (mode: ThemeMode) => writeSetting("ui.theme.mode", mode);

const actions: Action[] = [
  ...modes.map<Action>((m) => ({
    id: `theme.${m}`,
    title: m === "system" ? "Theme: match system" : `Theme: ${THEME_LABELS[m].toLowerCase()}`,
    group: "View",
    icon: icons[m],
    keywords: ["theme", "appearance", "colour", "color", "mode", m === "hc" ? "accessibility" : m, "contrast"],
    disabled: () => (getSetting("ui.theme.mode") === m ? "Already in use" : false),
    run: () => void setThemeMode(m),
  })),
  {
    id: "theme.toggle",
    title: "Toggle theme",
    group: "View",
    icon: Palette,
    shortcut: ["shift", "alt", "t"],
    keywords: ["dark", "light", "high contrast", "appearance"],
    run: () => void setThemeMode(nextTheme()),
  },
];
registerActions(actions);

/** "Theme" submenu with the current mode checked, for any context menu. */
export function themeMenu(): MenuEntry {
  const cur = getSetting("ui.theme.mode");
  return {
    kind: "submenu",
    label: "Theme",
    icon: Palette,
    items: modes.map((m) => ({ ...actionItem(`theme.${m}`, undefined, THEME_LABELS[m]), disabled: false, checked: cur === m }) as MenuEntry),
  };
}
