// Themes (P2b): dark, light and high contrast, or "match system". The choice
// is the per-user setting ui.theme.mode; this module puts the resolved theme
// on <html data-theme>, keeps a copy in localStorage for the no-flash head
// script in index.html (the pattern from https://nextjs.org/docs/app/guides/preventing-flash-before-hydration
// and swyx's "Avoiding Flash of Unthemed Code", https://swyx.io/avoid-fotc),
// and animates switches as one View Transition (a circular reveal from the
// pointer, https://drafts.csswg.org/css-view-transitions/) with CSS
// transitions off for that frame, so a switch never animates every colour
// on the page (next-themes' disableTransitionOnChange).
import { useSyncExternalStore } from "react";
import { reduceMotion } from "@/lib/motion";
import { getSetting, resolvedSetting, subscribeSetting } from "@/settings/store";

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

const mq = (q: string) => (typeof matchMedia === "function" ? matchMedia(q) : null);
const darkMq = mq("(prefers-color-scheme: dark)");
const contrastMq = mq("(prefers-contrast: more)");

const listeners = new Set<() => void>();
let current: ThemeName = (typeof document !== "undefined" && (document.documentElement.dataset.theme as ThemeName)) || "dark";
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

function wanted(): ThemeName {
  return resolveTheme(getSetting("ui.theme.mode") as ThemeMode, getSetting("ui.theme.system_contrast"), {
    dark: darkMq?.matches ?? true,
    moreContrast: contrastMq?.matches ?? false,
  });
}

/** Where the next reveal starts: the last pointer press (menu row, palette entry, settings control). */
let origin: { x: number; y: number } | null = null;
if (typeof window !== "undefined") window.addEventListener("pointerdown", (e) => (origin = { x: e.clientX, y: e.clientY }), { capture: true, passive: true });

function set(name: ThemeName) {
  const root = document.documentElement;
  root.setAttribute("data-theme-switching", "");
  root.dataset.theme = name;
  root.style.colorScheme = name === "light" ? "light" : "dark";
  document.querySelector('meta[name="color-scheme"]')?.setAttribute("content", root.style.colorScheme);
  current = name;
  version++;
  listeners.forEach((f) => f());
  // Transitions come back once the new colours have been painted.
  void root.offsetHeight;
  requestAnimationFrame(() => requestAnimationFrame(() => root.removeAttribute("data-theme-switching")));
}

function switchTo(name: ThemeName, animate: boolean) {
  if (name === current && document.documentElement.dataset.theme === name) return;
  const root = document.documentElement;
  const anim = getSetting("ui.theme.transition");
  const dur = getSetting("ui.theme.transition_duration") / getSetting("ui.motion.speed");
  const start = (document as Document & { startViewTransition?: (cb: () => void) => { finished: Promise<void> } }).startViewTransition;
  if (!animate || anim === "none" || !dur || !start || reduceMotion(matchMedia("(prefers-reduced-motion: reduce)").matches)) return set(name);
  const o = origin ?? { x: innerWidth / 2, y: 0 };
  root.style.setProperty("--k-theme-x", `${o.x}px`);
  root.style.setProperty("--k-theme-y", `${o.y}px`);
  root.style.setProperty("--k-theme-r", `${Math.hypot(Math.max(o.x, innerWidth - o.x), Math.max(o.y, innerHeight - o.y))}px`);
  root.style.setProperty("--k-theme-dur", `${dur}ms`);
  root.dataset.themeAnim = anim;
  start.call(document, () => set(name)).finished.finally(() => delete root.dataset.themeAnim);
}

function cache() {
  try {
    localStorage.setItem(THEME_CACHE_KEY, JSON.stringify({ mode: getSetting("ui.theme.mode"), contrast: getSetting("ui.theme.system_contrast") }));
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
  const sync = () => {
    if (!loaded()) return;
    cache();
    switchTo(wanted(), !first);
    first = false;
  };
  sync();
  const offs = [subscribeSetting("ui.theme.mode", sync), subscribeSetting("ui.theme.system_contrast", sync)];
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
