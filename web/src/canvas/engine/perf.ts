// Dev-only performance harness. In the browser console on the canvas:
//   await __kildPerf()            // 200 cards, 300 wires
//   await __kildPerf(500, 800)
// Seeds synthetic services into the environment cache (not the server),
// then scripts pan, zoom, a 20-card drag and wire settling, timing every
// animation frame. Reload to get rid of the synthetic services.
import { qk } from "@/api/queries";
import type { EnvironmentView, Resource, WireRef } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import type { CanvasStore } from "./store";

interface Stats {
  steps: number;
  /** Main-thread work per step: the scripted change + style + layout, plus every rAF callback (wire physics, culling…) averaged per step. */
  meanMs: number;
  p95Ms: number;
  maxMs: number;
  /** Steps over 8 ms of work (half a 60 Hz frame, leaving room for paint). */
  heavy: number;
}

// Time every requestAnimationFrame callback, so the canvas's own loops are counted
// even when the browser throttles frames (background tabs, automation).
let rafBusy = 0;
function patchRaf() {
  const orig = window.requestAnimationFrame.bind(window);
  window.requestAnimationFrame = (cb) =>
    orig((t) => {
      const s = performance.now();
      cb(t);
      rafBusy += performance.now() - s;
    });
  return () => void (window.requestAnimationFrame = orig);
}

const tick = () => new Promise<void>((r) => setTimeout(r, 16));
const frame = tick;

async function measure(steps: number, step: (t: number) => void): Promise<Stats> {
  const work: number[] = [];
  const probe = document.querySelector<HTMLElement>("[data-node-id]");
  for (let i = 0; i < steps; i++) {
    rafBusy = 0;
    const s = performance.now();
    step(i / steps);
    // Force style and layout now, so their cost lands in this step.
    probe?.getBoundingClientRect();
    document.querySelector(".k-world")?.getBoundingClientRect();
    const sync = performance.now() - s;
    await tick();
    work.push(sync + rafBusy);
  }
  work.sort((a, b) => a - b);
  const r = (v: number) => Math.round(v * 100) / 100;
  return {
    steps,
    meanMs: r(work.reduce((a, b) => a + b, 0) / work.length),
    p95Ms: r(work[Math.floor(work.length * 0.95)] ?? 0),
    maxMs: r(work.at(-1) ?? 0),
    heavy: work.filter((d) => d > 8).length,
  };
}

export async function runPerf(n = 200, m = 300) {
  const h = (window as unknown as { __kildCanvas?: { store: CanvasStore; envId: string } }).__kildCanvas;
  if (!h) throw new Error("Open a canvas first");
  const { store, envId } = h;
  const cols = Math.ceil(Math.sqrt(n * 2));
  const now = new Date().toISOString();
  const made = Array.from({ length: n }, (_, i) => ({
    id: `perf-${i}`,
    environmentId: envId,
    kind: "service",
    name: `svc-${i}`,
    icon: { kind: "emoji", value: ["🚀", "⚙️", "📦", "🌐", "⚡"][i % 5]! },
    internalHost: `svc-${i}.internal`,
    position: { x: (i % cols) * 300, y: Math.floor(i / cols) * 190 + 600 },
    volumes: [],
    references: [],
    hostname: `svc-${i}`,
    status: { state: "active", deploymentId: `d-${i}`, since: now },
    // Cast: a dev fixture, kept loose so API type changes don't break the build.
  })) as unknown as Resource[];
  const wires: WireRef[] = [];
  const seen = new Set<string>();
  for (let k = 0; wires.length < m && k < m * 10; k++) {
    const i = k % n;
    const j = (i + (k % 3 === 0 ? cols : 1 + (k % 4))) % n;
    const [a, b] = [`perf-${i}`, `perf-${j}`].sort() as [string, string];
    if (a === b || seen.has(a + b)) continue;
    seen.add(a + b);
    wires.push({ a, b, sources: ["vars"] });
  }
  const unpatch = patchRaf();
  const longTasks: number[] = [];
  const po = typeof PerformanceObserver !== "undefined" ? new PerformanceObserver((l) => l.getEntries().forEach((e) => longTasks.push(Math.round(e.duration)))) : null;
  try {
    po?.observe({ type: "longtask", buffered: false });
  } catch {
    /* longtask unsupported */
  }
  const tMount = performance.now();
  queryClient.setQueryData<EnvironmentView>(qk.env(envId), (v) => (v ? { ...v, resources: [...v.resources, ...made], wires: [...v.wires, ...wires] } : v));
  await frame();
  const mountMs = Math.round(performance.now() - tMount);
  for (let i = 0; i < 30; i++) await frame(); // settle

  const vp0 = store.vp;
  const pan = await measure(120, (t) => store.setVp({ ...vp0, x: vp0.x - Math.sin(t * Math.PI * 2) * 600, y: vp0.y - t * 300 }));
  const zoom = await measure(120, (t) => {
    const z = 0.4 + 0.8 * (0.5 - 0.5 * Math.cos(t * Math.PI * 2));
    const c = { x: store.size.w / 2, y: store.size.h / 2 };
    const wx = (c.x - vp0.x) / vp0.zoom;
    const wy = (c.y - vp0.y) / vp0.zoom;
    store.setVp({ x: c.x - wx * z, y: c.y - wy * z, zoom: z });
  });
  store.setVp({ x: 40, y: 40, zoom: 0.5 });
  for (let i = 0; i < 20; i++) await frame(); // let the newly visible cards mount first
  const drag = made.slice(0, 20).map((r) => r.id);
  const start = new Map(drag.map((id) => [id, { ...store.pos.get(id)! }]));
  store.setDragging(drag);
  const dragStats = await measure(120, (t) => {
    for (const id of drag) {
      const p = start.get(id)!;
      store.setPos(id, { x: p.x + Math.sin(t * Math.PI * 4) * 200, y: p.y + t * 150 });
    }
  });
  store.setDragging([]);
  const settle = await measure(60, () => {});
  store.setVp(vp0);
  unpatch();
  po?.disconnect();
  const rendered = document.querySelectorAll("[data-node-id]").length;
  const result = { cards: n, wires: wires.length, renderedCards: rendered, mountMs, longTasks, pan, zoom, drag: dragStats, settle };
  console.table({ pan, zoom, drag: dragStats, settle });
  return result;
}

(window as unknown as { __kildPerf?: typeof runPerf }).__kildPerf = runPerf;
