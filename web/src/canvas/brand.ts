// A service's brand colour, taken from its icon, for the ends of its wires.
// emoji / upload: the dominant vivid colour of the rendered pixels, found by a
// chroma-weighted hue histogram in OKLab (in the spirit of Android Palette's
// "vibrant" swatch). svgl: the curated `brands` table, else the most-used
// non-neutral fill of the logo SVG. lucide: monochrome, so neutral. The user's
// colour on the icon (Icon.color, which also tints a Lucide glyph) always wins. Results are cached in
// memory and localStorage; extraction runs off the render path and notifies
// subscribers when done.
import { createLucideIcon, type LucideIcon } from "lucide-react";
import { useSyncExternalStore } from "react";
import { actionItem } from "@/actions/registry";
import type { ID, Icon } from "@/api/types";
import { twemojiSrc } from "@/panel/emoji";
import { subscribeSvgl, svglReady, svglSrc, svglText } from "@/panel/icons";
import { getSetting, subscribeSetting } from "@/settings/store";
import { currentTheme, subscribeTheme } from "@/theme/theme";
import type { MenuEntry } from "@/ui/menu-types";
import { brands } from "./NodeIcon";
import { resourceOf, setIcon } from "./ops";

/** Colour used when an icon has no brand colour (and for colour_mode "neutral"). */
export const NEUTRAL = "var(--color-fg-subtle)";

// ---- OKLab (Björn Ottosson, https://bottosson.github.io/posts/oklab/) ----

export interface Lch {
  l: number;
  c: number;
  h: number;
}

const lin = (v: number) => {
  const c = v / 255;
  return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
};

export function oklab(r8: number, g8: number, b8: number): [number, number, number] {
  const r = lin(r8),
    g = lin(g8),
    b = lin(b8);
  const l = Math.cbrt(0.4122214708 * r + 0.5363325363 * g + 0.0514459929 * b);
  const m = Math.cbrt(0.2119034982 * r + 0.6806995451 * g + 0.1073969566 * b);
  const s = Math.cbrt(0.0883024619 * r + 0.2817188376 * g + 0.6299787005 * b);
  return [
    0.2104542553 * l + 0.793617785 * m - 0.0040720468 * s,
    1.9779984951 * l - 2.428592205 * m + 0.4505937099 * s,
    0.0259040371 * l + 0.7827717662 * m - 0.808675766 * s,
  ];
}

function toLch(L: number, a: number, b: number): Lch {
  return { l: L, c: Math.hypot(a, b), h: ((Math.atan2(b, a) * 180) / Math.PI + 360) % 360 };
}

/** #rgb, #rrggbb, #rrggbbaa or rgb()/rgba() → OKLCH; undefined if unparseable. */
export function parseColor(s: string): Lch | undefined {
  const t = s.trim().toLowerCase();
  let rgb: number[] | undefined;
  const hex = /^#([0-9a-f]{3,8})$/.exec(t)?.[1];
  if (hex && (hex.length === 3 || hex.length === 4)) rgb = [...hex.slice(0, 3)].map((d) => parseInt(d + d, 16));
  else if (hex && (hex.length === 6 || hex.length === 8)) rgb = [0, 2, 4].map((i) => parseInt(hex.slice(i, i + 2), 16));
  else {
    const m = /^rgba?\(\s*([\d.]+)[\s,]+([\d.]+)[\s,]+([\d.]+)/.exec(t);
    if (m) rgb = [m[1], m[2], m[3]].map(Number);
  }
  if (!rgb || rgb.some((v) => Number.isNaN(v))) return undefined;
  return toLch(...oklab(rgb[0]!, rgb[1]!, rgb[2]!));
}

// ---- pixel → colour (pure; jsdom has no canvas, so this is what's tested) ----

const ALPHA_MIN = 128; // half-transparent edge pixels blend with the background
const VIVID_C = 0.05; // OKLCH chroma under this reads as grey
const DARK_L = 0.2; // outlines and shadows
const LIGHT_L = 0.95; // highlights and paper-white
const VIVID_SHARE = 0.03; // a few coloured pixels in a grey emoji don't make it colourful
const BINS = 24; // 15° hue bins

/**
 * Dominant vivid colour of RGBA pixels: opaque pixels that aren't grey,
 * near-black or near-white vote for their hue bin weighted by chroma; the
 * winning bin (with its neighbours, so a hue split across a boundary isn't
 * penalised) is averaged in OKLab. Greyscale input falls back to the mean
 * colour. null when every pixel is transparent.
 */
export function dominantColor(px: ArrayLike<number>): Lch | null {
  const w = new Float64Array(BINS),
    wl = new Float64Array(BINS),
    wa = new Float64Array(BINS),
    wb = new Float64Array(BINS);
  let n = 0,
    vivid = 0,
    sl = 0,
    sa = 0,
    sb = 0;
  for (let i = 0; i + 3 < px.length; i += 4) {
    if (px[i + 3]! < ALPHA_MIN) continue;
    const [L, a, b] = oklab(px[i]!, px[i + 1]!, px[i + 2]!);
    n++;
    sl += L;
    sa += a;
    sb += b;
    const c = Math.hypot(a, b);
    if (c < VIVID_C || L < DARK_L || L > LIGHT_L) continue;
    vivid++;
    const k = Math.floor((((Math.atan2(b, a) * 180) / Math.PI + 360) % 360) / (360 / BINS)) % BINS;
    w[k]! += c;
    wl[k]! += c * L;
    wa[k]! += c * a;
    wb[k]! += c * b;
  }
  if (!n) return null;
  if (vivid < n * VIVID_SHARE) return toLch(sl / n, sa / n, sb / n);
  let best = 0,
    bestW = -1;
  for (let k = 0; k < BINS; k++) {
    const s = w[(k + BINS - 1) % BINS]! + w[k]! + w[(k + 1) % BINS]!;
    if (s > bestW) [best, bestW] = [k, s];
  }
  let tl = 0,
    ta = 0,
    tb = 0;
  for (const k of [(best + BINS - 1) % BINS, best, (best + 1) % BINS]) {
    tl += wl[k]!;
    ta += wa[k]!;
    tb += wb[k]!;
  }
  return toLch(tl / bestW, ta / bestW, tb / bestW);
}

/**
 * Most-used non-neutral colour among an SVG's fill / stop-color values
 * (attributes and inline styles); ties go to the more vivid colour.
 * shortcut: hex and rgb() only, no named colours or <style> class rules; extend when real SVGL logos land.
 */
export function svgColor(svg: string): Lch | null {
  const counts = new Map<string, number>();
  for (const m of svg.matchAll(/(?:fill|stop-color)\s*[=:]\s*["']?\s*(#[0-9a-fA-F]{3,8}\b|rgba?\([^)]*\))/g)) {
    const k = m[1]!.toLowerCase();
    counts.set(k, (counts.get(k) ?? 0) + 1);
  }
  let best: Lch | null = null,
    bestN = 0;
  for (const [s, cnt] of counts) {
    const c = parseColor(s);
    if (!c || c.c < VIVID_C) continue;
    if (cnt > bestN || (cnt === bestN && c.c > best!.c)) [best, bestN] = [c, cnt];
  }
  return best;
}

/** Clamp into the configured lightness / chroma range so dark or glaring brands read on the dark canvas. */
export function clampLch(c: Lch, minL: number, maxL: number, maxC: number): Lch {
  return { l: Math.min(Math.max(c.l, minL), Math.max(minL, maxL)), c: Math.min(c.c, maxC), h: c.h };
}

export const formatLch = (c: Lch) => `oklch(${c.l.toFixed(3)} ${c.c.toFixed(3)} ${c.h.toFixed(1)})`;

/** "Red #FF6B6B, Blue #6E8BFF" → presets; malformed parts are skipped. */
export function parsePresets(s: string): { name: string; color: string }[] {
  return s
    .split(",")
    .map((p) => /^\s*(.*?)\s*(#[0-9a-fA-F]{3,8})\s*$/.exec(p))
    .filter((m): m is RegExpExecArray => !!m)
    .map((m) => ({ name: m[1] || m[2]!, color: m[2]! }));
}

// ---- cache ----

type Entry = Lch | null; // null: no brand colour (neutral)

const STORE_KEY = "kild.brand-colors.v2"; // v2: emoji colours come from Twemoji, not the OS font
const mem = new Map<string, Entry>();
const pending = new Set<string>();
const listeners = new Set<() => void>();
const svgSources = new Map<string, string>();
let loaded = false;

function hash(s: string): string {
  let h = 0x811c9dc5; // FNV-1a
  for (let i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 0x01000193);
  return (h >>> 0).toString(36);
}

/** Upload values are data URLs, so long values are hashed to keep localStorage small. */
const keyOf = (icon: Icon) => `${icon.kind}:${icon.value.length > 64 ? `${hash(icon.value)}.${icon.value.length}` : icon.value}`;

function load() {
  if (loaded) return;
  loaded = true;
  try {
    const raw = JSON.parse(localStorage.getItem(STORE_KEY) ?? "{}") as Record<string, Entry>;
    for (const [k, v] of Object.entries(raw)) if (v === null || (typeof v?.l === "number" && typeof v.c === "number" && typeof v.h === "number")) mem.set(k, v);
  } catch {
    /* unavailable or corrupt: recompute */
  }
}

function persist(key: string, e: Entry) {
  try {
    const raw = JSON.parse(localStorage.getItem(STORE_KEY) ?? "{}") as Record<string, Entry>;
    raw[key] = e;
    localStorage.setItem(STORE_KEY, JSON.stringify(raw));
  } catch {
    /* quota or private mode: memory cache still works */
  }
}

function settle(key: string, e: Entry, save: boolean) {
  mem.set(key, e);
  if (save) persist(key, e);
  listeners.forEach((f) => f());
}

/** Draws on a small offscreen canvas and returns its RGBA pixels; null without canvas or when tainted. */
function pixels(size: number, draw: (g: CanvasRenderingContext2D) => void): Uint8ClampedArray | null {
  try {
    const cv = document.createElement("canvas");
    cv.width = cv.height = size;
    const g = cv.getContext("2d", { willReadFrequently: true });
    if (!g) return null;
    draw(g);
    return g.getImageData(0, 0, size, size).data;
  } catch {
    return null; // SecurityError on a cross-origin image without CORS
  }
}

const idle = (f: () => void) => (typeof requestIdleCallback === "function" ? requestIdleCallback(f, { timeout: 500 }) : setTimeout(f, 0));

function extract(key: string, icon: Icon) {
  if (pending.has(key) || typeof document === "undefined") return;
  pending.add(key);
  const size = getSetting("ui.canvas.brand.sample_size");
  const done = (px: Uint8ClampedArray | null) => settle(key, px ? dominantColor(px) : null, !!px);
  const fromImage = (url: string) => {
    const img = new Image();
    img.crossOrigin = "anonymous";
    img.decoding = "async";
    img.onload = () => idle(() => done(pixels(size, (g) => g.drawImage(img, 0, 0, size, size))));
    img.onerror = () => done(null);
    img.src = url;
  };
  if (icon.kind !== "emoji") return fromImage(icon.value);
  // the Twemoji the app draws; the font only when Twemoji has none
  void twemojiSrc(icon.value).then((src) => {
    if (src) return fromImage(src);
    idle(() =>
      done(
        pixels(size, (g) => {
          g.font = `${Math.round(size * 0.8)}px "Apple Color Emoji","Segoe UI Emoji","Noto Color Emoji",sans-serif`;
          g.textAlign = "center";
          g.textBaseline = "middle";
          g.fillText(icon.value, size / 2, size / 2);
        }),
      ),
    );
  });
}

/** Raw brand colour, or undefined while an extraction is still running. */
function rawColor(icon: Icon | undefined, name: string): Entry | undefined {
  if (!icon || icon.kind === "svgl") {
    // No icon: a service named like a known brand ("redis") still gets its colour.
    const v = (icon?.value ?? name).trim().toLowerCase();
    const b = brands[v];
    if (b) return parseColor(b.color) ?? null;
    const svg = svgSources.get(v) ?? svglText(v);
    if (svg) return svgColor(svg);
    if (icon && svglReady(v) === undefined) {
      void svglSrc(v); // the logo's colour once its chunk arrives (subscribe() listens)
      return undefined;
    }
    return null;
  }
  if (icon.kind !== "emoji" && icon.kind !== "upload") return null; // Lucide icons are monochrome
  load();
  const key = keyOf(icon);
  if (mem.has(key)) return mem.get(key);
  extract(key, icon);
  return undefined;
}

/** Hand the brand module a logo's SVG so svgl icons without a table entry get a colour (for the P1 SVGL packs). */
export function setSvgSource(value: string, svg: string) {
  svgSources.set(value.trim().toLowerCase(), svg);
  listeners.forEach((f) => f());
}

/** The colour a service gives its wires: the user override, else the clamped icon colour, else NEUTRAL. Never blocks. */
export function brandColor(icon: Icon | undefined, name: string): string {
  if (icon?.color) return icon.color;
  const e = rawColor(icon, name);
  if (!e) return NEUTRAL;
  const light = currentTheme() === "light"; // dark brands lift on the dark canvas, light ones sink on the light one
  return formatLch(
    clampLch(
      e,
      getSetting(light ? "ui.canvas.brand.light_min_lightness" : "ui.canvas.brand.min_lightness"),
      getSetting(light ? "ui.canvas.brand.light_max_lightness" : "ui.canvas.brand.max_lightness"),
      getSetting("ui.canvas.brand.max_chroma"),
    ),
  );
}

const CLAMP_KEYS = ["ui.canvas.brand.min_lightness", "ui.canvas.brand.max_lightness", "ui.canvas.brand.light_min_lightness", "ui.canvas.brand.light_max_lightness", "ui.canvas.brand.max_chroma"] as const;

function subscribe(f: () => void) {
  listeners.add(f);
  const offs = [...CLAMP_KEYS.map((k) => subscribeSetting(k, f)), subscribeSvgl(f), subscribeTheme(f)];
  return () => {
    listeners.delete(f);
    offs.forEach((off) => off());
  };
}

/** brandColor, re-rendering when an extraction finishes or a clamp setting changes. */
export function useBrandColor(icon: Icon | undefined, name: string): string {
  return useSyncExternalStore(subscribe, () => brandColor(icon, name));
}

// brandColor under a new identity whenever a colour may have changed (useBrandColors).
let lookup: typeof brandColor = (icon, name) => brandColor(icon, name);
const subscribeLookup = (f: () => void) =>
  subscribe(() => {
    lookup = (icon, name) => brandColor(icon, name);
    f();
  });

/**
 * brandColor for lists (one hook, many services): a function whose identity
 * changes with any colour. Pass it to the helper (`refColor(a, id, color)`) so
 * the React Compiler, which memoizes a call by its arguments, runs it again.
 */
export function useBrandColors(): typeof brandColor {
  return useSyncExternalStore(subscribeLookup, () => lookup);
}

// ---- Colour menu ----

const swatches = new Map<string, LucideIcon>();
/** A filled dot as a LucideIcon, so menu rows can show the swatch. */
function swatch(color: string): LucideIcon {
  let s = swatches.get(color);
  if (!s) swatches.set(color, (s = createLucideIcon("swatch", [["circle", { key: "s", cx: "12", cy: "12", r: "8", stroke: "none", style: { fill: color } }]])));
  return s;
}

/** "Colour" submenu for a service: curated swatches (ui.canvas.brand.presets) and "Use icon colour"; writes Icon.color. */
export function colourMenu(envId: ID, id: ID): MenuEntry {
  const r = resourceOf(envId, id);
  const icon = r?.icon;
  if (!r || !icon) return { kind: "submenu", label: "Colour", disabled: "Service not found", items: [] };
  const current = icon.color?.toLowerCase();
  const { color: _drop, ...plain } = icon;
  return {
    kind: "submenu",
    label: "Colour",
    icon: swatch(brandColor(icon, r.name)),
    items: [
      { kind: "item", label: "Use icon colour", icon: swatch(brandColor(plain, r.name)), checked: !current, onSelect: () => void (current && setIcon(envId, id, plain)) },
      { kind: "separator" },
      ...parsePresets(getSetting("ui.canvas.brand.presets")).map(
        (p): MenuEntry => {
          const next: Icon = { ...plain, color: p.color };
          return { kind: "item", label: p.name, icon: swatch(p.color), checked: current === p.color.toLowerCase(), onSelect: () => void setIcon(envId, id, next) };
        },
      ),
      { kind: "separator" },
      actionItem("service.changeIcon", { targets: [id] }, "Custom colour…"),
    ],
  };
}
