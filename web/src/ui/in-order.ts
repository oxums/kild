// What loads, arrives from the top down: as long as something shows a placeholder, what follows it waits
// unseen, and comes once its place is known. So a card that turns out taller or shorter than its placeholder
// moves nothing anybody looks at. The same idea as React's <SuspenseList revealOrder="forwards">, for data
// that is not fetched with Suspense (https://web.dev/articles/optimize-cls, "animations and dynamic content").
//
//   <div ref={inOrder} className="overflow-y-auto">
//
// A placeholder is every <Skeleton>, and <Hold /> for what shows nothing while it loads. Nothing that was
// shown is hidden again, and nothing waits longer than ui.feedback.order_wait.
import { reduceMotion } from "@/lib/motion";
import { getSetting } from "@/settings/store";

/** What is still loading. */
export const HOLD = ".k-skeleton:not(.h-full, [data-k-fixed]), [data-k-hold]"; // one that fills its box has the size of what comes
const WAITS = "data-k-waits"; // ui.css hides it

const has = (e: Element) => e.matches(HOLD) || !!e.querySelector(HOLD);

function come(e: Element) {
  e.removeAttribute(WAITS);
  if (!e.isConnected) return;
  const still = reduceMotion(typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches);
  e.animate?.([{ opacity: 0, translate: still ? "none" : "0 6px" }, {}], { duration: 320 / getSetting("ui.motion.speed"), easing: "cubic-bezier(0.22, 1.2, 0.36, 1)" });
}

/**
 * Lets what is in `el` arrive in order; a ref by itself. Somebody who was led to one place in it (a link, a
 * reload) stays there: `from` is what has to stay where it is, and what is above it waits for what lies between them.
 */
export function inOrder(el: HTMLElement | null, from?: () => Element | null | undefined): (() => void) | undefined {
  if (!el || !getSetting("ui.feedback.order_wait")) return;
  const waiting = new Set<Element>();
  const over = new WeakSet<Element>(); // placeholders nothing waits for any more
  let timer: ReturnType<typeof setTimeout> | undefined;

  const look = (added?: Element[]) => {
    const holds = [...el.querySelectorAll(HOLD)].filter((h) => !over.has(h));
    if (added && !waiting.size && (!added.length || !holds.length)) return;
    const later = new Set<Element>();
    const fresh = (e: Element) => !added || added.some((a) => a.contains(e)) || [...waiting].some((w) => w.contains(e)); // nobody has seen it yet
    const add = (e: Element, shown: boolean) => {
      if (!fresh(e) || e.contains(document.activeElement)) return; // a field that takes the keyboard as it comes would lose it unseen
      const more = shown && (e.matches(HOLD) || (!e.textContent?.trim() && e.ariaBusy !== "true" && has(e))); // the next line of the same placeholder
      if (!more) later.add(e);
    };
    const around = (hold: Element, side: "nextElementSibling" | "previousElementSibling") => {
      const busy = hold.closest("[aria-busy=true]");
      for (let p: Element | null = busy && busy !== el && el.contains(busy) ? busy : hold; p && p !== el; p = p.parentElement) for (let s = p[side]; s; s = s[side]) add(s, !hold.matches("[data-k-hold]"));
    };
    const at = from?.();
    const top = el.getBoundingClientRect().top;
    const below = holds.find((h) => {
      if (at) return at.compareDocumentPosition(h) & Node.DOCUMENT_POSITION_FOLLOWING;
      const r = h.getBoundingClientRect();
      return !r.height || r.bottom > top; // the browser holds the view when something above it grows
    });
    if (below) around(below, "nextElementSibling");
    const above = at && holds.filter((h) => at.compareDocumentPosition(h) & Node.DOCUMENT_POSITION_PRECEDING).at(-1);
    if (above) {
      around(above, "previousElementSibling");
      let top: Element = above; // as much of its card as nobody has seen yet
      while (top.parentElement && !top.parentElement.contains(at) && fresh(top.parentElement)) top = top.parentElement;
      add(top, false);
    }
    for (const e of waiting) if (!later.has(e)) come(e);
    for (const e of later) e.setAttribute(WAITS, "");
    waiting.clear();
    for (const e of later) waiting.add(e);
    if (!waiting.size) {
      clearTimeout(timer);
      timer = undefined;
    } else
      timer ??= setTimeout(() => {
        timer = undefined;
        for (const h of el.querySelectorAll(HOLD)) over.add(h);
        look([]);
      }, getSetting("ui.feedback.order_wait"));
  };

  look();
  let clicked = -Infinity;
  const click = () => (clicked = performance.now());
  el.addEventListener("click", click, true);
  const seen = new MutationObserver((list) => {
    const gone = new Set(list.flatMap((m) => [...m.removedNodes])); // a row that only moved is not new
    const added = list.flatMap((m) => [...m.addedNodes].filter((n) => n instanceof Element).filter((n) => !gone.has(n)));
    // What a click opens is there at once, whatever loads above it. 500 ms is what browsers count as an answer to it (LayoutShift.hadRecentInput).
    // An answer that loads itself (a tab) ends that: its next cards arrive in order.
    if (added.some(has)) clicked = -Infinity;
    look(performance.now() - clicked < 500 ? [] : added);
  });
  seen.observe(el, { childList: true, subtree: true });
  return () => {
    seen.disconnect();
    el.removeEventListener("click", click, true);
    clearTimeout(timer);
    for (const e of waiting) e.removeAttribute(WAITS);
  };
}
