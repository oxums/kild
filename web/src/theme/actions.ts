// Theme actions (theme.*): the command palette lists them, the theme picker
// (ThemePicker.tsx) runs the same functions, and Settings writes the same
// ui.theme.* settings. Themes stay out of right-click menus (owner's call).
import { Contrast, Monitor, Moon, Palette, Sun, SwatchBook } from "lucide-react";
import { registerActions, type Action } from "@/actions/registry";
import { setOverlay } from "@/shell/overlays";
import { writeSetting } from "@/settings/screen-write";
import { getSetting } from "@/settings/store";
import { toast } from "@/ui/toast";
import { KILD, PALETTES, SEEDS, paletteInfo, type PaletteKind } from "./palettes";
import { currentTheme, nextTheme, THEME_LABELS, type ThemeMode } from "./theme";

const icons = { system: Monitor, dark: Moon, light: Sun, hc: Contrast } as const;
const modes: ThemeMode[] = ["system", "dark", "light", "hc"];

/** Switch appearance (Settings, palette, picker). Saved per user; the reveal starts at the pointer. */
export const setThemeMode = (mode: ThemeMode) => writeSetting("ui.theme.mode", mode);

/**
 * Shows a palette. With a fixed appearance it switches to the palette's own
 * (Nord switches to dark); with "Match system" it becomes that appearance's
 * palette and shows when the system is in it, as GitHub's day/night themes do.
 */
export function applyPalette(kind: PaletteKind, id: string) {
  const mode = getSetting("ui.theme.mode");
  void writeSetting(`ui.theme.${kind}`, id);
  if (mode !== "system") {
    if (mode !== kind) void setThemeMode(kind);
    return;
  }
  if (currentTheme() !== kind)
    toast({
      title: `${paletteInfo(kind, id)?.label ?? id} is your ${kind} theme`,
      description: `Kild matches your system, which is ${currentTheme() === "hc" ? "in high contrast" : `${currentTheme()} now`}, so it shows when the system turns ${kind}. Pick ${kind === "dark" ? "Dark" : "Light"} under Appearance to use it now.`,
      tone: "info",
    });
}

/** Makes a palette the one "Match system" uses for its appearance, and turns Match system on. */
export function paletteForSystem(kind: PaletteKind, id: string) {
  void writeSetting(`ui.theme.${kind}`, id);
  if (getSetting("ui.theme.mode") !== "system") void setThemeMode("system");
}

/**
 * Picks a theme colour. The colour tints the Kild palette, so the appearance
 * on screen goes back to Kild if it showed a named palette (a colour and a
 * palette are one choice or the other).
 */
export function applyColor(id: string) {
  void writeSetting("ui.theme.color", id);
  const kind = currentTheme();
  if (kind === "hc")
    return void toast({
      title: "High contrast keeps its own colours",
      description: "The colour tints the dark and light Kild themes. Pick Dark, Light or Match system under Appearance to see it.",
      tone: "info",
    });
  if (getSetting(`ui.theme.${kind}`) !== KILD) void writeSetting(`ui.theme.${kind}`, KILD);
}

const actions: Action[] = [
  {
    id: "theme.picker",
    title: "Theme…",
    group: "View",
    icon: SwatchBook,
    keywords: ["theme", "appearance", "palette", "colour", "color", "dark", "light", "customize"],
    run: () => setOverlay("theme"),
  },
  ...modes.map<Action>((m) => ({
    id: `theme.${m}`,
    title: m === "system" ? "Theme: match system" : `Theme: ${THEME_LABELS[m].toLowerCase()}`,
    group: "View",
    icon: icons[m],
    keywords: ["theme", "appearance", "colour", "color", "mode", m === "hc" ? "accessibility" : m, "contrast"],
    disabled: () => (getSetting("ui.theme.mode") === m ? "Already in use" : false),
    run: () => void setThemeMode(m),
  })),
  ...PALETTES.filter((p) => p.id !== KILD).map<Action>((p) => ({
    id: `theme.palette.${p.id}`,
    title: `Theme: ${p.label}`,
    group: "View",
    icon: p.kind === "dark" ? Moon : Sun,
    keywords: ["theme", "palette", "appearance", p.kind, ...p.label.toLowerCase().split(" ")],
    disabled: () => (currentTheme() === p.kind && getSetting(`ui.theme.${p.kind}`) === p.id ? "Already in use" : false),
    run: () => applyPalette(p.kind, p.id),
  })),
  {
    id: "theme.palette.kild",
    title: "Theme: Kild",
    group: "View",
    icon: Palette,
    keywords: ["theme", "palette", "default", "reset"],
    disabled: () => (currentTheme() !== "hc" && getSetting(`ui.theme.${currentTheme() as PaletteKind}`) === KILD ? "Already in use" : false),
    run: () => applyPalette(currentTheme() === "light" ? "light" : "dark", KILD),
  },
  ...SEEDS.map<Action>((s) => ({
    id: `theme.color.${s.id}`,
    title: `Theme colour: ${s.label}`,
    group: "View",
    icon: Palette,
    keywords: ["theme", "colour", "color", "tint", "accent", s.id],
    disabled: () => (getSetting("ui.theme.color") === s.id && currentTheme() !== "hc" && getSetting(`ui.theme.${currentTheme() as PaletteKind}`) === KILD ? "Already in use" : false),
    run: () => applyColor(s.id),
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
