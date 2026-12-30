// The high-contrast theme meets WCAG 2.2 AAA (1.4.6, 7:1) for every text
// token on every surface; the light theme meets AA (4.5:1) for body and muted
// text. Every named palette and every colour seed (in both appearances) meets
// AA for body and muted text, 3:1 for subtle text, and WCAG 1.4.11's 3:1 for
// the accent and state colours and for text on the accent. Values are read
// from the stylesheets, so a token edit is checked.
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { settingDefs } from "@/settings/defs.gen";
import { oklchToHex } from "./oklch";
import { KILD, MAX_SEED_C, PALETTES, SEEDS, seedOf } from "./palettes";
import { resolveLook, resolveTheme } from "./theme";

// vitest runs from web/; jsdom's import.meta.url is not a file URL.
const css = readFileSync(resolve(process.cwd(), "src/styles/themes.css"), "utf8");
const base = readFileSync(resolve(process.cwd(), "src/styles/app.css"), "utf8");
const palettes = readFileSync(resolve(process.cwd(), "src/styles/palettes.css"), "utf8");

function block(src: string, selector: string): Record<string, string> {
  const start = src.indexOf(selector);
  const body = src.slice(src.indexOf("{", start) + 1, src.indexOf("\n}", start));
  return Object.fromEntries([...body.matchAll(/(--[\w-]+):\s*([^;]+);/g)].map((m) => [m[1]!, m[2]!.trim()]));
}

/** A token's colour: a user-colour var() is its fallback; a seed oklch() is evaluated at hue h and chroma factor c. */
function color(expr: string, h = 0, c = 1): string {
  const v = /^var\(--k-[\w-]+, (.+)\)$/.exec(expr);
  if (v) expr = v[1]!;
  const o = /^oklch\(([\d.]+) calc\(([\d.]+) \* var\(--k-seed-c, 1\)\) var\(--k-seed-h\)\)$/.exec(expr);
  if (o) return oklchToHex(Number(o[1]), Number(o[2]) * c, h);
  if (/^#[0-9a-f]{6}$/i.test(expr)) return expr;
  throw new Error(`cannot evaluate ${expr}`);
}

function lum(hex: string): number {
  const v = hex.replace("#", "");
  const [r, g, b] = [0, 2, 4].map((i) => parseInt(v.slice(i, i + 2), 16) / 255).map((c) => (c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4));
  return 0.2126 * r! + 0.7152 * g! + 0.0722 * b!;
}
const ratio = (a: string, b: string) => {
  const [x, y] = [lum(a), lum(b)].sort((p, q) => q - p);
  return (x! + 0.05) / (y! + 0.05);
};

const surfaces = ["--color-bg", "--color-canvas", "--color-surface", "--color-surface-2", "--color-surface-3"];

describe("theme contrast", () => {
  it("high contrast: every text token ≥ 7:1 on every surface, solid lines ≥ 3:1", () => {
    const t = block(css, ':root[data-theme="hc"]');
    for (const fg of ["--color-fg", "--color-fg-muted", "--color-fg-subtle", "--color-fg-faint"])
      for (const bg of surfaces) expect(ratio(t[fg]!, t[bg]!), `${fg} on ${bg}`).toBeGreaterThanOrEqual(7);
    for (const bg of surfaces) expect(ratio(t["--color-line"]!, t[bg]!), `line on ${bg}`).toBeGreaterThanOrEqual(3);
    // The default focus ring (ui.theme.hc.focus_color) against the darkest and lightest surfaces.
    for (const bg of surfaces) expect(ratio("#ffd60a", t[bg]!)).toBeGreaterThanOrEqual(7);
  });

  it("light: body and muted text ≥ 4.5:1 on every surface", () => {
    const t = block(css, ':root[data-theme="light"]');
    for (const fg of ["--color-fg", "--color-fg-muted", "--color-fg-subtle"])
      for (const bg of surfaces) expect(ratio(t[fg]!, t[bg]!), `${fg} on ${bg}`).toBeGreaterThanOrEqual(4.5);
  });

  it("dark: body text ≥ 7:1 (unchanged base theme)", () => {
    const t = block(base, "@theme {");
    for (const bg of surfaces) expect(ratio(t["--color-fg"]!, t[bg]!)).toBeGreaterThanOrEqual(7);
  });
});

const darkBase = { ...block(base, "@theme {"), "--color-on-accent": "#ffffff" };
const lightBase = { ...darkBase, ...block(css, ':root[data-theme="light"]') };
const states = ["--color-accent", "--color-live", "--color-building", "--color-crashed", "--color-restarting", "--color-paused", "--color-warning"];

/** Every failing pair, so one run shows all of a palette's problems. */
function failures(t: Record<string, string>, fallback: Record<string, string>, h = 0, c = 1): string[] {
  const g = (k: string) => color(t[k] ?? fallback[k]!, h, c);
  const out: string[] = [];
  for (const bg of surfaces)
    for (const [fg, min] of [["--color-fg", 4.5], ["--color-fg-muted", 4.5], ["--color-fg-subtle", 3]] as const)
      if (ratio(g(fg), g(bg)) < min) out.push(`${fg} on ${bg}: ${ratio(g(fg), g(bg)).toFixed(2)}`);
  // Only the states a palette sets: the rest are the light theme's mixes of the user's colours.
  for (const s of states.filter((k) => t[k]))
    for (const bg of ["--color-bg", "--color-surface"]) if (ratio(g(s), g(bg)) < 3) out.push(`${s} on ${bg}: ${ratio(g(s), g(bg)).toFixed(2)}`);
  if (ratio(g("--color-on-accent"), g("--color-accent")) < 3) out.push(`text on accent: ${ratio(g("--color-on-accent"), g("--color-accent")).toFixed(2)}`);
  return out;
}

describe("palettes", () => {
  const named = PALETTES.filter((p) => p.id !== KILD);
  it.each(named.map((p) => [p.id, p.kind] as const))("%s (%s): text, accent and states readable on every surface", (id, kind) => {
    const t = block(palettes, `:root[data-theme="${kind}"][data-palette="${id}"]`);
    expect(t["--color-bg"], "the palette sets its own surfaces").toBeDefined();
    expect(failures(t, kind === "dark" ? darkBase : lightBase)).toEqual([]);
  });

  it("every colour seed, and custom colours of any hue, pass in dark and light", () => {
    for (const kind of ["dark", "light"] as const) {
      const t = block(palettes, `:root[data-theme="${kind}"][data-seed]`);
      const fallback = kind === "dark" ? darkBase : lightBase;
      for (const s of SEEDS) expect(failures(t, fallback, s.hue, 1), `${kind} ${s.id}`).toEqual([]);
      for (let h = 0; h < 360; h += 10) for (const c of [0, MAX_SEED_C]) expect(failures(t, fallback, h, c), `${kind} hue ${h} chroma ${c}`).toEqual([]);
    }
  });

  it("the dark mini-card tokens equal the base dark theme", () => {
    const t = block(palettes, '[data-theme-preview="dark"] {');
    for (const [k, v] of Object.entries(t)) if (k !== "--color-on-accent") expect(v, k).toBe(darkBase[k as keyof typeof darkBase]);
  });

  it("ids match the settings' options", () => {
    const opts = (key: string) => settingDefs.find((d) => d.key === key)?.options;
    expect(opts("ui.theme.dark")).toEqual(PALETTES.filter((p) => p.kind === "dark").map((p) => p.id));
    expect(opts("ui.theme.light")).toEqual(PALETTES.filter((p) => p.kind === "light").map((p) => p.id));
    expect(opts("ui.theme.color")).toEqual([...SEEDS.map((s) => s.id), "custom"]);
  });

  it("seedOf: grey is no tint, a custom colour keeps its hue with chroma capped", () => {
    expect(seedOf("grey", "#4d94f5")).toBeNull();
    expect(seedOf("blue", "#000000")).toEqual({ h: 258, c: 1 });
    const s = seedOf("custom", "#ff0000")!;
    expect(s.h).toBeGreaterThan(20);
    expect(s.h).toBeLessThan(35);
    expect(s.c).toBe(MAX_SEED_C);
    expect(seedOf("custom", "not a colour")).toBeNull();
  });
});

describe("resolveLook", () => {
  const slots = { dark: "nord", light: KILD };
  const seed = { h: 258, c: 1 };
  it("a named palette wins over the colour; Kild takes the colour", () => {
    expect(resolveLook("dark", slots, seed)).toEqual({ kind: "dark", palette: "nord", seed: null });
    expect(resolveLook("light", slots, seed)).toEqual({ kind: "light", palette: null, seed });
    expect(resolveLook("light", slots, null)).toEqual({ kind: "light", palette: null, seed: null });
  });
  it("high contrast keeps its own colours", () => {
    expect(resolveLook("hc", { dark: "nord", light: "paper" }, seed)).toEqual({ kind: "hc", palette: null, seed: null });
  });
  it("match system picks the dark or light slot", () => {
    const both = { dark: "dracula", light: "catppuccin-latte" };
    expect(resolveLook(resolveTheme("system", true, { dark: true, moreContrast: false }), both, null).palette).toBe("dracula");
    expect(resolveLook(resolveTheme("system", true, { dark: false, moreContrast: false }), both, null).palette).toBe("catppuccin-latte");
  });
});

describe("resolveTheme", () => {
  const sys = (dark: boolean, moreContrast = false) => ({ dark, moreContrast });
  it("fixed modes ignore the system", () => {
    expect(resolveTheme("light", true, sys(true, true))).toBe("light");
    expect(resolveTheme("hc", true, sys(false))).toBe("hc");
  });
  it("system follows appearance, and contrast when allowed", () => {
    expect(resolveTheme("system", true, sys(true))).toBe("dark");
    expect(resolveTheme("system", true, sys(false))).toBe("light");
    expect(resolveTheme("system", true, sys(false, true))).toBe("hc");
    expect(resolveTheme("system", false, sys(false, true))).toBe("light");
  });
});

describe("shadows", () => {
  // Tailwind copies a shadow token's value into its utility: a value there never changes with the theme.
  it("every shadow token points at a variable that light and high contrast set", () => {
    const names = [...base.matchAll(/^\s+--shadow-(\w+): (.+);/gm)];
    expect(names.map((m) => m[1])).toEqual(["pop", "float", "node", "bar"]);
    for (const [, n, v] of names) {
      expect(v).toBe(`var(--k-shadow-${n})`);
      for (const theme of ["light", "hc"]) expect(block(css, `:root[data-theme="${theme}"]`)[`--k-shadow-${n}`], `${n} in ${theme}`).toBeDefined();
    }
  });
});
