// The named palettes (src/styles/palettes.css) and the colour seeds, in picker
// order. Ids are the values of ui.theme.dark, ui.theme.light and
// ui.theme.color (core/config/ui_theme.go); a test keeps them in step.
import { hexToOklch } from "./oklch";

export type PaletteKind = "dark" | "light";
export interface PaletteInfo {
  id: string;
  label: string;
  kind: PaletteKind;
  /** Where the palette comes from, for the picker's tooltip. */
  credit: string;
}

/** The Kild palette, tinted by the theme colour. */
export const KILD = "kild";

export const PALETTES: PaletteInfo[] = [
  { id: KILD, label: "Kild", kind: "dark", credit: "Kild, tinted by your theme colour" },
  { id: "oled", label: "OLED black", kind: "dark", credit: "Kild: true black for OLED screens" },
  { id: "nord", label: "Nord", kind: "dark", credit: "Nord by Arctic Ice Studio (MIT)" },
  { id: "dracula", label: "Dracula", kind: "dark", credit: "Dracula by Zeno Rocha (MIT)" },
  { id: "tokyo-night", label: "Tokyo Night", kind: "dark", credit: "Tokyo Night by enkia (MIT)" },
  { id: "catppuccin-mocha", label: "Catppuccin Mocha", kind: "dark", credit: "Catppuccin (MIT)" },
  { id: "catppuccin-macchiato", label: "Catppuccin Macchiato", kind: "dark", credit: "Catppuccin (MIT)" },
  { id: "catppuccin-frappe", label: "Catppuccin Frappé", kind: "dark", credit: "Catppuccin (MIT)" },
  { id: "gruvbox-dark", label: "Gruvbox", kind: "dark", credit: "Gruvbox by Pavel Pertsev (MIT/X11)" },
  { id: "rose-pine", label: "Rosé Pine", kind: "dark", credit: "Rosé Pine (MIT)" },
  { id: "solarized-dark", label: "Solarized Dark", kind: "dark", credit: "Solarized by Ethan Schoonover (MIT)" },
  { id: "one-dark", label: "One Dark", kind: "dark", credit: "One Dark from Atom (MIT)" },
  { id: "everforest-dark", label: "Everforest", kind: "dark", credit: "Everforest by sainnhe (MIT)" },
  { id: "kanagawa", label: "Kanagawa", kind: "dark", credit: "Kanagawa by rebelot (MIT)" },
  { id: "espresso", label: "Espresso", kind: "dark", credit: "Kild: roasted browns and cream" },
  { id: KILD, label: "Kild", kind: "light", credit: "Kild, tinted by your theme colour" },
  { id: "paper", label: "Paper", kind: "light", credit: "Kild: warm paper and ink" },
  { id: "crema", label: "Crema", kind: "light", credit: "Kild: cream and coffee" },
  { id: "catppuccin-latte", label: "Catppuccin Latte", kind: "light", credit: "Catppuccin (MIT)" },
  { id: "gruvbox-light", label: "Gruvbox Light", kind: "light", credit: "Gruvbox by Pavel Pertsev (MIT/X11)" },
  { id: "rose-pine-dawn", label: "Rosé Pine Dawn", kind: "light", credit: "Rosé Pine (MIT)" },
  { id: "solarized-light", label: "Solarized Light", kind: "light", credit: "Solarized by Ethan Schoonover (MIT)" },
  { id: "everforest-light", label: "Everforest Light", kind: "light", credit: "Everforest by sainnhe (MIT)" },
];

export const paletteInfo = (kind: PaletteKind, id: string) => PALETTES.find((p) => p.kind === kind && p.id === id);

/** Chrome's colour row, as OKLCH hues. Grey is no tint: the untinted Kild look. */
export const SEEDS = [
  { id: "grey", label: "Grey", hue: 0 },
  { id: "blue", label: "Blue", hue: 258 },
  { id: "aqua", label: "Aqua", hue: 222 },
  { id: "green", label: "Green", hue: 150 },
  { id: "viridian", label: "Viridian", hue: 180 },
  { id: "citron", label: "Citron", hue: 105 },
  { id: "orange", label: "Orange", hue: 52 },
  { id: "apricot", label: "Apricot", hue: 72 },
  { id: "rose", label: "Rose", hue: 18 },
  { id: "pink", label: "Pink", hue: 350 },
  { id: "fuchsia", label: "Fuchsia", hue: 325 },
  { id: "violet", label: "Violet", hue: 298 },
] as const;

export interface Seed {
  h: number;
  /** Chroma factor: 1 for the row; a custom colour's own, up to MAX_SEED_C. */
  c: number;
}

/** palettes.css is tested up to this chroma factor. */
export const MAX_SEED_C = 1.5;

/** The tint a theme colour means, or null for grey (no tint). */
export function seedOf(color: string, custom: string): Seed | null {
  if (color === "custom") {
    if (!/^#[0-9a-f]{6}$/i.test(custom)) return null;
    const [, c, h] = hexToOklch(custom);
    return { h: Math.round(h), c: Math.round(Math.min(MAX_SEED_C, c / 0.11) * 100) / 100 };
  }
  const s = SEEDS.find((x) => x.id === color);
  return s && s.id !== "grey" ? { h: s.hue, c: 1 } : null;
}
