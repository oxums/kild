import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { holdInView } from "./hold";

let resized: () => void;
beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal("ResizeObserver", class { constructor(f: () => void) { resized = f; } observe() {} disconnect() { resized = () => undefined; } });
});
afterEach(() => (vi.useRealTimers(), vi.unstubAllGlobals()));

function page() {
  document.body.innerHTML = '<div id="s" style="overflow-y:auto"><div>charts</div><section id="t"></section></div>';
  const t = document.getElementById("t")!;
  t.scrollIntoView = vi.fn();
  return { t, scroller: document.getElementById("s")! };
}
const opts = (loading = false) => ({ loading: vi.fn(() => loading), onArrive: vi.fn(), onEnd: vi.fn() });

it("goes back to its place when something above loads late, until the page is quiet", () => {
  const { t, scroller } = page();
  const o = opts();
  holdInView(() => t, o);
  scroller.dispatchEvent(new Event("scrollend"));
  expect(o.onArrive).toHaveBeenCalledOnce();
  vi.advanceTimersByTime(1000);
  const n = vi.mocked(t.scrollIntoView).mock.calls.length;
  resized();
  expect(t.scrollIntoView).toHaveBeenCalledTimes(n + 1);
  expect(t.scrollIntoView).toHaveBeenLastCalledWith({ block: "center", behavior: "auto" });
  vi.advanceTimersByTime(1100);
  expect(o.onEnd).not.toHaveBeenCalled();
  vi.advanceTimersByTime(200);
  expect(o.onEnd).toHaveBeenCalledOnce();
});

it("lets go when the person scrolls, and waits while something loads", () => {
  const { t } = page();
  const o = opts(true);
  holdInView(() => t, o);
  vi.advanceTimersByTime(5000);
  expect(o.onEnd).not.toHaveBeenCalled();
  window.dispatchEvent(new Event("wheel"));
  expect(o.onEnd).toHaveBeenCalledOnce();
});
