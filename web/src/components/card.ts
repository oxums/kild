import type { MouseEvent } from "react";

/**
 * A card is opened by the button stretched under its content (its first one).
 * What lies above that button to have a tooltip (a badge, a cut text) would
 * swallow the click: this hands it on. The button gets the focus too, so it
 * comes back there when what opened closes.
 */
export function clickCard(e: MouseEvent) {
  const t = e.target;
  // Not a button of the card itself, nor something its popover drew elsewhere.
  if (!(t instanceof Element) || !e.currentTarget.contains(t) || t.closest("button, a")) return;
  const open = e.currentTarget.querySelector("button");
  open?.focus({ preventScroll: true });
  open?.click();
}
