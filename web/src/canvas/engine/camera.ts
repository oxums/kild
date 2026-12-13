// Viewport motion: spring-animated jumps (zoom buttons, fit, focus), the
// glide that smooths mouse-wheel notches, and pan momentum after a fling.
// Only one runs at a time per canvas; any new input stops the others.
import { animate } from "motion/react";
import { getSetting } from "@/settings/store";
import { lerpVp, type Vp } from "./math";
import type { CanvasStore } from "./store";

interface Motion {
  stop(): void;
  /** Where a smooth-wheel glide is heading. */
  target?: Vp;
}

const running = new WeakMap<CanvasStore, Motion>();

export function stopCamera(store: CanvasStore) {
  running.get(store)?.stop();
  running.delete(store);
}

/** Spring the viewport to `target` (the ui.canvas.zoom_duration spring, snappy bounce). */
export function animateTo(store: CanvasStore, target: Vp, reduce: boolean): Promise<void> {
  stopCamera(store);
  const dur = getSetting("ui.canvas.zoom_duration") / 1000 / getSetting("ui.motion.speed");
  if (reduce || dur <= 0 || !store.size.w) {
    store.setVp(target);
    return Promise.resolve();
  }
  const from = store.vp;
  const size = { ...store.size };
  const c = animate(0, 1, {
    type: "spring",
    duration: dur,
    bounce: getSetting("ui.motion.snappy.bounce"),
    onUpdate: (t) => store.setVp(lerpVp(from, target, t, size)),
  });
  running.set(store, { stop: () => c.stop() });
  return c.then(() => {
    if (running.get(store)?.stop === undefined) return;
  });
}

/** Where the viewport is heading: a glide's target, else where it is. */
export function cameraTarget(store: CanvasStore): Vp {
  return running.get(store)?.target ?? store.vp;
}

/**
 * Ease toward `target` with frame-rate independent exponential smoothing
 * (ui.canvas.input.smooth_follow per 60 Hz frame). Further notches retarget
 * the same glide, so fast scrolling accumulates instead of stuttering.
 */
export function glideTo(store: CanvasStore, target: Vp) {
  const cur = running.get(store);
  if (cur?.target) {
    cur.target = target;
    return;
  }
  stopCamera(store);
  let raf = 0;
  let last = 0;
  const m: Motion = {
    target,
    stop: () => cancelAnimationFrame(raf),
  };
  const frame = (now: number) => {
    const dt = last ? Math.min(now - last, 100) : 16.67;
    last = now;
    const t = m.target!;
    const k = 1 - Math.pow(1 - getSetting("ui.canvas.input.smooth_follow"), dt / 16.67);
    const v = store.vp;
    const zoom = v.zoom * Math.pow(t.zoom / v.zoom, k);
    const next = { x: v.x + (t.x - v.x) * k, y: v.y + (t.y - v.y) * k, zoom };
    const done = Math.abs(t.x - next.x) < 0.3 && Math.abs(t.y - next.y) < 0.3 && Math.abs(t.zoom - next.zoom) < 1e-4;
    store.setVp(done ? t : next);
    if (done) running.delete(store);
    else raf = requestAnimationFrame(frame);
  };
  raf = requestAnimationFrame(frame);
  running.set(store, m);
}

/** Pan momentum: keep moving at (vx, vy) px/ms, losing ui.canvas.pan.friction per frame. */
export function fling(store: CanvasStore, vx: number, vy: number) {
  stopCamera(store);
  let raf = 0;
  let last = 0;
  const frame = (now: number) => {
    const dt = last ? Math.min(now - last, 50) : 16.67;
    last = now;
    const keep = Math.pow(getSetting("ui.canvas.pan.friction"), dt / 16.67);
    vx *= keep;
    vy *= keep;
    const v = store.vp;
    store.setVp({ ...v, x: v.x + vx * dt, y: v.y + vy * dt });
    if (Math.hypot(vx, vy) < 0.02) running.delete(store);
    else raf = requestAnimationFrame(frame);
  };
  raf = requestAnimationFrame(frame);
  running.set(store, { stop: () => cancelAnimationFrame(raf) });
}
