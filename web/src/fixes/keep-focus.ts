// A button that was pressed goes away with the state it belonged to (Run,
// Stage, Suggest fixes), and without help the keyboard starts again at the top
// of the page.
import { useLayoutEffect, useRef } from "react";

/**
 * For the element around such buttons: a focus inside goes on with the first
 * button of the new state, whose element says `data-phase`. `wait`: it stays on
 * the element itself (tabIndex -1), where a second Enter does nothing.
 */
export function useKeepFocus(phase: string, wait = false) {
  const ref = useRef<HTMLDivElement>(null);
  const inside = useRef(false);
  useLayoutEffect(() => {
    const now = ref.current?.querySelector(`[data-phase="${phase}"]`);
    if (!inside.current || now?.contains(document.activeElement)) return;
    (wait ? ref.current : now?.querySelector("button"))?.focus({ preventScroll: true });
  }, [phase, wait]);
  return { ref, onFocus: () => void (inside.current = true), onBlur: () => void (inside.current = false) };
}
