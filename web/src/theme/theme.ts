// Themes (P2b): dark, light and high contrast, or "match system". The choice
// is the per-user setting ui.theme.mode; this module puts the resolved theme
// on <html data-theme>, the dark or light palette (ui.theme.dark/light) on
// data-palette, or the Kild palette's colour tint (ui.theme.color) on
// data-seed with --k-seed-h/--k-seed-c (src/styles/palettes.css), keeps a copy in localStorage for the no-flash head
// script in index.html (the pattern from https://nextjs.org/docs/app/guides/preventing-flash-before-hydration
// and swyx's "Avoiding Flash of Unthemed Code", https://swyx.io/avoid-fotc),
// and animates switches as one View Transition (a circular reveal from the
// pointer, https://drafts.csswg.org/css-view-transitions/) with CSS
// transitions off for that frame, so a switch never animates every colour
// on the page (next-themes' disableTransitionOnChange).
import { useSyncExternalStore } from "react";
import { reduceMotion } from "@/lib/motion";
import { getSetting, resolvedSetting, subscribeSetting } from "@/settings/store";
import { KILD, seedOf, type Seed } from "./palettes";

export type ThemeMode = "system" | "dark" | "light" | "hc";
export type ThemeName = "dark" | "light" | "hc";

/** localStorage key read by the head script in index.html. Keep both in step. */
export const THEME_CACHE_KEY = "kild.theme";

export const THEME_LABELS: Record<ThemeMode, string> = { system: "Match system", dark: "Dark", light: "Light", hc: "High contrast" };

/** Pure: the theme a mode means given the system's appearance. Mirrored in index.html. */
export function resolveTheme(mode: ThemeMode, followContrast: boolean, sys: { dark: boolean; moreContrast: boolean }): ThemeName {
  if (mode !== "system") return mode;
  if (followContrast && sys.moreContrast) return "hc";
  return sys.dark ? "dark" : "light";
}

/** What the page looks like: the appearance, plus a named palette or a Kild colour tint (never both). */
export interface Look {
  kind: ThemeName;
  palette: string | null;
  seed: Seed | null;
}

/** Pure: the palette or tint an appearance shows. High contrast keeps its own colours. Mirrored in index.html. */
export function resolveLook(kind: ThemeName, slots: { dark: string; light: string }, seed: Seed | null): Look {
  if (kind === "hc") return { kind, palette: null, seed: null };
  const palette = slots[kind];
  return palette && palette !== KILD ? { kind, palette, seed: null } : { kind, palette: null, seed };
}

const lookKey = (l: Look) => `${l.kind}|${l.palette ?? ""}|${l.seed ? `${l.seed.h},${l.seed.c}` : ""}`;

const mq = (q: string) => (typeof matchMedia === "function" ? matchMedia(q) : null);
const darkMq = mq("(prefers-color-scheme: dark)");
const contrastMq = mq("(prefers-contrast: more)");

const listeners = new Set<() => void>();
let current: ThemeName = (typeof document !== "undefined" && (document.documentElement.dataset.theme as ThemeName)) || "dark";
/** The applied look, as a key; the head script's is unknown, so the first sync always applies. */
let currentKey = "";
/** Bumped after every switch: canvas-drawn colours (charts) re-read their tokens. */
let version = 0;

export function currentTheme(): ThemeName {
  return current;
}

export function subscribeTheme(f: () => void) {
  listeners.add(f);
  return () => listeners.delete(f);
}

export function useTheme(): ThemeName {
  return useSyncExternalStore(subscribeTheme, currentTheme);
}

/** Changes whenever the theme does; a dependency for code that bakes colours. */
export function useThemeVersion(): number {
  return useSyncExternalStore(subscribeTheme, () => version);
}

function wanted(): Look {
  const kind = resolveTheme(getSetting("ui.theme.mode") as ThemeMode, getSetting("ui.theme.system_contrast"), {
    dark: darkMq?.matches ?? true,
    moreContrast: contrastMq?.matches ?? false,
  });
  return resolveLook(kind, { dark: getSetting("ui.theme.dark"), light: getSetting("ui.theme.light") }, wantedSeed());
}

const wantedSeed = () => seedOf(getSetting("ui.theme.color"), getSetting("ui.theme.custom_color"));

/** Where the next reveal starts: the last pointer press (menu row, palette entry, settings control). */
let origin: { x: number; y: number } | null = null;
if (typeof window !== "undefined") window.addEventListener("pointerdown", (e) => (origin = { x: e.clientX, y: e.clientY }), { capture: true, passive: true });

function set(look: Look) {
  const { kind: name, palette, seed } = look;
  const root = document.documentElement;
  root.setAttribute("data-theme-switching", "");
  root.dataset.theme = name;
  if (palette) root.dataset.palette = palette;
  else delete root.dataset.palette;
  if (seed) {
    root.dataset.seed = "";
    root.style.setProperty("--k-seed-h", String(seed.h));
    root.style.setProperty("--k-seed-c", String(seed.c));
  } else delete root.dataset.seed;
  root.style.colorScheme = name === "light" ? "light" : "dark";
  document.querySelector('meta[name="color-scheme"]')?.setAttribute("content", root.style.colorScheme);
  current = name;
  currentKey = lookKey(look);
  version++;
  listeners.forEach((f) => f());
  // Transitions come back once the new colours have been painted (no forced reflow here: it cost a whole
  // extra style and layout pass). During a reveal they come back when it ends, not mid-animation.
  if (!revealing) requestAnimationFrame(() => requestAnimationFrame(() => root.removeAttribute("data-theme-switching")));
}

/** A reveal is running: later changes apply at once inside it. */
let revealing = false;
let quiet = false;

/** Runs f (setting writes) and applies the theme change it causes without a reveal: a custom colour being dragged. */
export function withoutReveal(f: () => void) {
  quiet = true;
  f();
  queueMicrotask(() => (quiet = false)); // after the sync f queued
}

function switchTo(look: Look, animate: boolean) {
  if (lookKey(look) === currentKey) return;
  if (revealing) return set(look);
  const root = document.documentElement;
  const anim = getSetting("ui.theme.transition");
  const dur = getSetting("ui.theme.transition_duration") / getSetting("ui.motion.speed");
  const start = (document as Document & { startViewTransition?: (cb: () => void) => { ready: Promise<void>; finished: Promise<void> } }).startViewTransition;
  if (!animate || anim === "none" || !dur || !start || reduceMotion(matchMedia("(prefers-reduced-motion: reduce)").matches)) return set(look);
  const o = origin ?? { x: innerWidth / 2, y: 0 };
  const r = Math.hypot(Math.max(o.x, innerWidth - o.x), Math.max(o.y, innerHeight - o.y));
  revealing = true;
  const vt = start.call(document, () => set(look));
  // Animated on the snapshot itself (Web Animations, not CSS variables on :root): nothing on the page is
  // restyled to start it, and the browser can run it off the main thread.
  void vt.ready
    .then(() =>
      root.animate(
        anim === "fade" ? { opacity: [0, 1] } : { clipPath: [`circle(0px at ${o.x}px ${o.y}px)`, `circle(${r}px at ${o.x}px ${o.y}px)`] },
        { duration: dur, easing: anim === "fade" ? "cubic-bezier(0.23, 1, 0.32, 1)" : "cubic-bezier(0.32, 0.72, 0, 1)", fill: "both", pseudoElement: "::view-transition-new(root)" },
      ),
    )
    .catch(() => {});
  vt.finished.finally(() => {
    revealing = false;
    root.removeAttribute("data-theme-switching");
  });
}

function cache() {
  try {
    // Older pages wrote only mode and contrast; the head script treats missing fields as the Kild palette, untinted.
    const v = { mode: getSetting("ui.theme.mode"), contrast: getSetting("ui.theme.system_contrast"), dark: getSetting("ui.theme.dark"), light: getSetting("ui.theme.light"), seed: wantedSeed() };
    localStorage.setItem(THEME_CACHE_KEY, JSON.stringify(v));
  } catch {
    /* private mode: the head script falls back to dark */
  }
}

/** Applies the theme now and on every setting or system change. Returns a disposer. */
export function startTheme(): () => void {
  // Until the server's settings arrive the head script's choice stands; the
  // generated default must not flash over a cached light theme.
  const loaded = () => resolvedSetting("ui.theme.mode") !== undefined;
  let first = true;
  const run = () => {
    if (!loaded()) return;
    cache();
    switchTo(wanted(), !first && !quiet);
    first = false;
  };
  // One switch (one reveal) for settings written together, e.g. a palette and the appearance.
  let queued = false;
  const sync = () => {
    if (queued) return;
    queued = true;
    queueMicrotask(() => {
      queued = false;
      run();
    });
  };
  run();
  const keys = ["ui.theme.mode", "ui.theme.system_contrast", "ui.theme.dark", "ui.theme.light", "ui.theme.color", "ui.theme.custom_color"];
  const offs = keys.map((k) => subscribeSetting(k, sync));
  const onSys = () => getSetting("ui.theme.mode") === "system" && sync();
  darkMq?.addEventListener("change", onSys);
  contrastMq?.addEventListener("change", onSys);
  return () => {
    offs.forEach((off) => off());
    darkMq?.removeEventListener("change", onSys);
    contrastMq?.removeEventListener("change", onSys);
  };
}

/** The next theme in the cycle dark → light → high contrast → dark ("Toggle theme"). */
export function nextTheme(): ThemeMode {
  const order: ThemeName[] = ["dark", "light", "hc"];
  return order[(order.indexOf(current) + 1) % order.length]!;
}
