/**
 * A chip is about to go with its button, which has the focus: that goes to the button
 * of the next chip, else of the one before, else to what `or` finds. Without it the
 * keyboard is back at the top of the page. Each button has its name in data-chip;
 * left are the names that stay.
 */
export function passFocus(name: string, left: readonly string[], within: Element | null, or: () => HTMLElement | null | undefined) {
  const all = [...(within?.querySelectorAll<HTMLElement>("[data-chip]") ?? [])];
  const at = all.findIndex((b) => b.dataset.chip === name);
  const stays = (b: HTMLElement) => left.includes(b.dataset.chip!);
  (all.slice(at + 1).find(stays) ?? all.slice(0, Math.max(0, at)).findLast(stays) ?? or())?.focus({ preventScroll: true });
}
