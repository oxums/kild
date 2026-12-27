// Goes to a place low on a page that is still loading, and stays there: charts
// and logs above it arrive later and would push it away. Corrections happen in
// a ResizeObserver, after layout and before paint, so they are not seen
// (https://web.dev/articles/resize-observer). It ends when the page has been
// quiet for a while, or at once when the person scrolls, clicks or types.
import { reduceMotion } from "@/lib/motion";

/** Nothing changed its size and nothing loads for this long: the page has settled. */
const QUIET_MS = 1200;
/** A page that never settles is let go. */
const MOST_MS = 20_000;

const scrollerOf = (el: HTMLElement): HTMLElement => {
  let p = el.parentElement;
  while (p && !/auto|scroll/.test(getComputedStyle(p).overflowY)) p = p.parentElement;
  return p ?? document.documentElement;
};

/** Returns a cancel that does not call onEnd. */
export function holdInView(target: () => HTMLElement | null, o: { loading(): boolean; onArrive(): void; onEnd(): void }): () => void {
  const first = target();
  if (!first) return () => undefined;
  const scroller = scrollerOf(first);
  const reduce = reduceMotion(typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches);
  let arrived = false;
  let quiet: ReturnType<typeof setTimeout>;
  const aim = () => target()?.scrollIntoView({ block: "center", behavior: arrived || reduce ? "auto" : "smooth" });
  const arrive = () => {
    if (arrived) return;
    arrived = true;
    aim();
    o.onArrive();
  };
  const settle = () => {
    clearTimeout(quiet);
    quiet = setTimeout(() => {
      arrive(); // no scrollend: it was in view already, or the browser has none
      if (o.loading()) settle();
      else end();
    }, QUIET_MS);
  };
  const sizes = new ResizeObserver(() => {
    aim();
    settle();
  });
  const watch = () => [...scroller.children].forEach((c) => sizes.observe(c));
  const added = new MutationObserver(watch); // a skeleton replaced by its charts
  const stop = () => {
    clearTimeout(quiet);
    clearTimeout(most);
    sizes.disconnect();
    added.disconnect();
    scroller.removeEventListener("scrollend", arrive);
    for (const t of ["wheel", "touchmove", "pointerdown", "keydown"]) window.removeEventListener(t, end, true);
  };
  const end = () => {
    stop();
    o.onEnd();
  };
  const most = setTimeout(end, MOST_MS);
  scroller.addEventListener("scrollend", arrive);
  for (const t of ["wheel", "touchmove", "pointerdown", "keydown"]) window.addEventListener(t, end, { capture: true, passive: true });
  added.observe(scroller, { childList: true });
  watch();
  aim();
  settle();
  return stop;
}
