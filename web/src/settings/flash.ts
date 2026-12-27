// "You are here" for a setting or field opened from a link: scroll it to the
// middle of its scroller and light it up with an accent ring that fades, plus a
// small spring pop. Like GitHub's highlighted #L12 line and VS Code's focus on
// "go to setting", but it fades so the page goes back to normal by itself.
// Ring and tint are box-shadow, outline and background (no size change, so no
// layout shift); the pop is transform only.
import { animate } from "motion/react";
import { reduceMotion, springOf } from "@/lib/motion";
import { getSetting } from "./store";

const ACCENT = (pct: number) => `color-mix(in oklab, var(--color-accent) ${pct}%, transparent)`;

/**
 * focus: the control to put the keyboard on (without scrolling twice).
 * outset: ring outside the element (form fields with room around them); the
 * default is an inset ring and tint (rows inside a clipped card).
 */
export function revealAndFlash(el: HTMLElement, focus?: HTMLElement | null, outset = false) {
  toCenter(el);
  focus?.focus({ preventScroll: true });
  flash(el, outset);
}

export function toCenter(el: HTMLElement) {
  const reduce = reduceMotion(typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches);
  el.scrollIntoView({ block: "center", behavior: reduce ? "auto" : "smooth" });
}

/** The light alone, for an element already in view. */
export function flash(el: HTMLElement, outset = false) {
  const reduce = reduceMotion(typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches);
  const ms = getSetting("ui.settings.highlight_duration") / getSetting("ui.motion.speed");
  if (ms <= 0) return;
  const frame = (pct: number, tint: number) =>
    outset
      ? { outline: `1.5px solid ${ACCENT(pct)}`, outlineOffset: "4px" }
      : { boxShadow: `inset 0 0 0 1.5px ${ACCENT(pct)}`, backgroundColor: ACCENT(tint) };
  el.animate([frame(60, 10), { ...frame(60, 10), offset: 0.55 }, frame(0, 0)], { duration: ms, easing: "ease-out" });
  if (!reduce) void animate(el, { scale: [0.985, 1] }, springOf("bouncy"));
}
