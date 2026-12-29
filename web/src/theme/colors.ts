// Theme tokens as concrete colours, for code that paints on a <canvas> or
// bakes colours into a file (uPlot charts, exports): CSS custom properties
// hold unresolved text such as color-mix(), so each token is resolved once
// per theme through the browser itself and cached.
import { useSyncExternalStore } from "react";
import { subscribeAll } from "@/settings/store";
import { currentTheme, subscribeTheme, type ThemeName } from "./theme";

const cache = new Map<string, string>();
// themedColor under a new identity whenever its answers may change (useThemedColor).
let themed: typeof themedColor = (hex) => themedColor(hex);
const renew = () => {
  cache.clear();
  themed = (hex) => themedColor(hex);
};
subscribeTheme(renew);
subscribeAll(renew); // ui.color.* and the light-theme colour depth feed the tokens

function subscribeThemed(f: () => void) {
  const offs = [subscribeTheme(f), subscribeAll(f)];
  return () => offs.forEach((off) => off());
}

/**
 * themedColor for render (a legend of many colours): a function whose identity
 * changes with the theme and settings. Call it in place of themedColor, so the
 * React Compiler, which memoizes a call by its arguments, runs it again.
 */
export function useThemedColor(): typeof themedColor {
  return useSyncExternalStore(subscribeThemed, () => themed);
}

let probe: HTMLElement | null = null;
let ctx: CanvasRenderingContext2D | null = null;

/** "#rrggbb" or "#rrggbbaa" for any CSS colour, via a 1×1 canvas. */
function toHex(css: string): string {
  ctx ??= document.createElement("canvas").getContext("2d", { willReadFrequently: true });
  if (!ctx) return css;
  ctx.clearRect(0, 0, 1, 1);
  ctx.fillStyle = "#000";
  ctx.fillStyle = css;
  ctx.fillRect(0, 0, 1, 1);
  const [r, g, b, a] = ctx.getImageData(0, 0, 1, 1).data;
  const h = (n: number) => n.toString(16).padStart(2, "0");
  return `#${h(r!)}${h(g!)}${h(b!)}${a === 255 ? "" : h(a!)}`;
}

/** Any CSS colour expression (var(), color-mix()) as hex in the current theme. */
function resolve(key: string, expr: string, fallback: string): string {
  const hit = cache.get(key);
  if (hit) return hit;
  if (typeof document === "undefined") return fallback;
  if (!probe) {
    probe = document.createElement("span");
    probe.style.display = "none";
    document.body.append(probe);
  }
  probe.style.color = "";
  probe.style.color = expr;
  const css = getComputedStyle(probe).color;
  const out = css ? toHex(css) : fallback;
  cache.set(key, out);
  return out;
}

/**
 * A user-picked colour (dashboard palette, chart series) adjusted to the theme
 * the same way themes.css adjusts ui.color.*: darkened for light, lifted for
 * high contrast, unchanged on dark.
 */
export function themedColor(hex: string): string {
  const t = currentTheme();
  if (t === "dark") return hex;
  const expr = t === "light" ? `color-mix(in oklab, ${hex} var(--k-light-mix, 72%), black)` : `color-mix(in oklab, ${hex} 70%, white)`;
  return resolve(`themed:${hex}`, expr, hex);
}

/** A token (e.g. "--color-cpu") as a hex colour in the current theme; fallback when unresolvable. */
export function tokenColor(name: string, fallback = "#888888"): string {
  return resolve(name, `var(${name})`, fallback);
}

/** Any CSS colour ("oklch(…)", "var(--…)") as hex: what files opened elsewhere understand. */
export const cssHex = (expr: string) => resolve(`css:${expr}`, expr, "#888888");

/** Hex with an alpha byte ("#4d94f5" + 0.2 → "#4d94f533"); colours that already carry alpha are returned unchanged. */
export function withAlpha(hex: string, alpha: number): string {
  if (!/^#[0-9a-f]{6}$/i.test(hex)) return hex;
  return hex + Math.round(Math.max(0, Math.min(1, alpha)) * 255).toString(16).padStart(2, "0");
}

/**
 * Tokens as they resolve in another theme (exports in a fixed theme). The
 * theme is swapped on <html> and back inside one task with transitions off,
 * so nothing is painted in between.
 */
export function tokensIn(theme: ThemeName, names: string[]): Record<string, string> {
  const root = document.documentElement;
  const was = root.dataset.theme;
  const swap = was !== theme;
  if (swap) {
    root.setAttribute("data-theme-switching", "");
    root.dataset.theme = theme;
  }
  try {
    return Object.fromEntries(names.map((n) => [n, resolve(`${theme}|${n}|${Date.now()}`, `var(${n})`, "#888888")]));
  } finally {
    for (const k of [...cache.keys()]) if (k.startsWith(`${theme}|`)) cache.delete(k);
    if (swap) {
      root.dataset.theme = was;
      requestAnimationFrame(() => requestAnimationFrame(() => root.removeAttribute("data-theme-switching")));
    }
  }
}
