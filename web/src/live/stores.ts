// Hot live data kept OUTSIDE React and the query cache: 1 s metric samples and
// per-wire traffic. Components subscribe by id and draw imperatively (canvas or
// SVG via refs), so a tick never re-renders the node tree.

/** Last N samples for one resource, oldest first when read with at(). */
export class MetricWindow {
  readonly cap: number;
  count = 0;
  private head = 0; // next write index
  readonly t: Float64Array;
  readonly netIn: Float32Array; // bytes/s received
  readonly netOut: Float32Array; // bytes/s sent
  readonly mem: Float32Array; // bytes
  readonly swap: Float32Array; // bytes moved to disk, beside mem
  readonly cpu: Float32Array; // cores
  readonly gpu: Float32Array; // how busy its GPUs are, 0 to 100
  readonly gpuMem: Float32Array; // bytes used of their memory
  readonly req: Float32Array; // functions: HTTP requests per second
  readonly inv: Float32Array; // functions: invocations per second (every trigger)
  /** Some sample reported memory: the resource has a workload whose stats are collected (function cards draw RAM and CPU only then). */
  stats = false;
  memLimit = 0;
  diskUsed = 0;
  diskLimit = 0;
  /** Latest only (no history kept here): processes and disk I/O bytes/s, where the backend reports them (sandboxes). */
  pids = 0;
  ioRead = 0;
  ioWrite = 0;

  constructor(cap: number) {
    this.cap = cap;
    this.t = new Float64Array(cap);
    this.netIn = new Float32Array(cap);
    this.netOut = new Float32Array(cap);
    this.mem = new Float32Array(cap);
    this.swap = new Float32Array(cap);
    this.cpu = new Float32Array(cap);
    this.gpu = new Float32Array(cap);
    this.gpuMem = new Float32Array(cap);
    this.req = new Float32Array(cap);
    this.inv = new Float32Array(cap);
  }

  push(t: number, netIn: number, netOut: number, mem: number, cpu: number, req = 0, inv = 0, swap = 0, gpu = 0, gpuMem = 0) {
    const i = this.head;
    this.t[i] = t;
    this.netIn[i] = netIn;
    this.netOut[i] = netOut;
    this.mem[i] = mem;
    this.swap[i] = swap;
    this.cpu[i] = cpu;
    this.gpu[i] = gpu;
    this.gpuMem[i] = gpuMem;
    this.req[i] = req;
    this.inv[i] = inv;
    if (mem > 0) this.stats = true;
    this.head = (i + 1) % this.cap;
    if (this.count < this.cap) this.count++;
  }

  /** Physical index of the k-th oldest sample (0 ≤ k < count). */
  at(k: number): number {
    return (this.head - this.count + k + this.cap) % this.cap;
  }

  latest(): number {
    return this.count ? this.at(this.count - 1) : -1;
  }
}

export interface MetricInput {
  resourceId: string;
  cpu: number;
  memoryBytes: number;
  memoryLimitBytes: number;
  swapBytes?: number;
  /** Of all its GPUs together. */
  gpuPercent?: number;
  gpuMemoryBytes?: number;
  netRxBps: number;
  netTxBps: number;
  diskUsedBytes: number;
  diskLimitBytes: number;
  pids?: number;
  ioReadBps?: number;
  ioWriteBps?: number;
  requestsPerSec?: number;
  invocationsPerSec?: number;
}

type Listener = () => void;

class MetricsStore {
  private windows = new Map<string, MetricWindow>();
  private listeners = new Map<string, Set<Listener>>();
  /** Samples kept per resource; ui.canvas.sparkline_window / 1 s. Set by settings. */
  capacity = 300;

  get(resourceId: string): MetricWindow {
    let w = this.windows.get(resourceId);
    if (!w || w.cap !== this.capacity) {
      const next = new MetricWindow(this.capacity);
      if (w) for (let k = Math.max(0, w.count - this.capacity); k < w.count; k++) {
        const i = w.at(k);
        next.push(w.t[i]!, w.netIn[i]!, w.netOut[i]!, w.mem[i]!, w.cpu[i]!, w.req[i]!, w.inv[i]!, w.swap[i]!, w.gpu[i]!, w.gpuMem[i]!);
      }
      if (w) next.stats ||= w.stats;
      w = next;
      this.windows.set(resourceId, w);
    }
    return w;
  }

  push(timeMs: number, samples: MetricInput[]) {
    for (const s of samples) {
      const w = this.get(s.resourceId);
      const last = w.latest();
      // Older than what we hold: a backfill arriving after a REST fill already covered it.
      if (last >= 0 && timeMs <= w.t[last]!) continue;
      w.push(timeMs, s.netRxBps, s.netTxBps, s.memoryBytes, s.cpu, s.requestsPerSec ?? 0, s.invocationsPerSec ?? 0, s.swapBytes ?? 0, s.gpuPercent ?? 0, s.gpuMemoryBytes ?? 0);
      w.memLimit = s.memoryLimitBytes;
      w.diskUsed = s.diskUsedBytes;
      w.diskLimit = s.diskLimitBytes;
      w.pids = s.pids ?? 0;
      w.ioRead = s.ioReadBps ?? 0;
      w.ioWrite = s.ioWriteBps ?? 0;
    }
    if (this.depth > 0) for (const s of samples) this.dirty.add(s.resourceId);
    else for (const s of samples) this.listeners.get(s.resourceId)?.forEach((f) => f());
  }

  /**
   * Fills in history the live stream doesn't hold (REST backfill): points before the
   * first sample, and inside gaps (a reconnect). A point is kept only when no live
   * sample lies within `tol` ms of it, so covered stretches keep their live samples.
   */
  fill(resourceId: string, pts: { t: number[]; netIn: number[]; netOut: number[]; mem: number[]; cpu: number[]; req?: number[]; inv?: number[]; swap?: number[]; gpu?: number[]; gpuMem?: number[] }, tol: number) {
    const w = this.get(resourceId);
    const have = Array.from({ length: w.count }, (_, k) => w.at(k));
    const rows: [number, number, number, number, number, number, number, number, number, number][] = have.map((i) => [w.t[i]!, w.netIn[i]!, w.netOut[i]!, w.mem[i]!, w.cpu[i]!, w.req[i]!, w.inv[i]!, w.swap[i]!, w.gpu[i]!, w.gpuMem[i]!]);
    let j = 0;
    let added = 0;
    for (let p = 0; p < pts.t.length; p++) {
      const t = pts.t[p]!;
      while (j < have.length && w.t[have[j]!]! < t) j++;
      const near = Math.min(j < have.length ? w.t[have[j]!]! - t : Infinity, j > 0 ? t - w.t[have[j - 1]!]! : Infinity);
      if (near <= tol) continue;
      rows.push([t, pts.netIn[p] ?? 0, pts.netOut[p] ?? 0, pts.mem[p] ?? 0, pts.cpu[p] ?? 0, pts.req?.[p] ?? 0, pts.inv?.[p] ?? 0, pts.swap?.[p] ?? 0, pts.gpu?.[p] ?? 0, pts.gpuMem?.[p] ?? 0]);
      added++;
    }
    if (!added) return;
    rows.sort((a, b) => a[0] - b[0]);
    const next = new MetricWindow(this.capacity);
    next.memLimit = w.memLimit;
    next.diskUsed = w.diskUsed;
    next.diskLimit = w.diskLimit;
    next.stats = w.stats;
    for (const r of rows.slice(-this.capacity)) next.push(...r);
    this.windows.set(resourceId, next);
    if (this.depth > 0) this.dirty.add(resourceId);
    else this.listeners.get(resourceId)?.forEach((f) => f());
  }

  private depth = 0;
  private dirty = new Set<string>();

  /** Run fn with notifications held, then notify each touched resource once (backfills). */
  batch(fn: () => void) {
    this.depth++;
    try {
      fn();
    } finally {
      if (--this.depth === 0) {
        const ids = [...this.dirty];
        this.dirty.clear();
        for (const id of ids) this.listeners.get(id)?.forEach((f) => f());
      }
    }
  }

  subscribe(resourceId: string, f: Listener): () => void {
    let set = this.listeners.get(resourceId);
    if (!set) this.listeners.set(resourceId, (set = new Set()));
    set.add(f);
    return () => set.delete(f);
  }

  clear() {
    this.windows.clear();
  }
}

export interface WireSample {
  aToB: number;
  bToA: number;
  t: number;
}

class WireStore {
  private values = new Map<string, WireSample>();
  private listeners = new Set<Listener>();

  static key(a: string, b: string) {
    return a < b ? `${a}|${b}` : `${b}|${a}`;
  }

  /** Traffic between a and b, oriented: fromAtoB is bytes/s flowing from `a` to `b` as passed. */
  get(a: string, b: string): { fromAtoB: number; fromBtoA: number; t: number } | undefined {
    const v = this.values.get(WireStore.key(a, b));
    if (!v) return undefined;
    return a < b ? { fromAtoB: v.aToB, fromBtoA: v.bToA, t: v.t } : { fromAtoB: v.bToA, fromBtoA: v.aToB, t: v.t };
  }

  push(timeMs: number, wires: { a: string; b: string; aToBBps: number; bToABps: number }[]) {
    for (const w of wires) this.values.set(WireStore.key(w.a, w.b), { aToB: w.aToBBps, bToA: w.bToABps, t: timeMs });
    this.listeners.forEach((f) => f());
  }

  subscribe(f: Listener): () => void {
    this.listeners.add(f);
    return () => this.listeners.delete(f);
  }
}

export const metricsStore = new MetricsStore();
export const wireStore = new WireStore();
export { WireStore };
