// The high-contrast theme meets WCAG 2.2 AAA (1.4.6, 7:1) for every text
// token on every surface; the light theme meets AA (4.5:1) for body and muted
// text. Values are read from the stylesheets, so a token edit is checked.
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { resolveTheme } from "./theme";

// vitest runs from web/; jsdom's import.meta.url is not a file URL.
const css = readFileSync(resolve(process.cwd(), "src/styles/themes.css"), "utf8");
const base = readFileSync(resolve(process.cwd(), "src/styles/app.css"), "utf8");

function block(src: string, selector: string): Record<string, string> {
  const start = src.indexOf(selector);
  const body = src.slice(src.indexOf("{", start) + 1, src.indexOf("\n}", start));
  return Object.fromEntries([...body.matchAll(/(--[\w-]+):\s*([^;]+);/g)].map((m) => [m[1]!, m[2]!.trim()]));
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
