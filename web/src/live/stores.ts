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
  readonly cpu: Float32Array; // cores
  memLimit = 0;
  diskUsed = 0;
  diskLimit = 0;

  constructor(cap: number) {
    this.cap = cap;
    this.t = new Float64Array(cap);
    this.netIn = new Float32Array(cap);
    this.netOut = new Float32Array(cap);
    this.mem = new Float32Array(cap);
    this.cpu = new Float32Array(cap);
  }

  push(t: number, netIn: number, netOut: number, mem: number, cpu: number) {
    const i = this.head;
    this.t[i] = t;
    this.netIn[i] = netIn;
    this.netOut[i] = netOut;
    this.mem[i] = mem;
    this.cpu[i] = cpu;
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
  netRxBps: number;
  netTxBps: number;
  diskUsedBytes: number;
  diskLimitBytes: number;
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
        next.push(w.t[i]!, w.netIn[i]!, w.netOut[i]!, w.mem[i]!, w.cpu[i]!);
      }
      w = next;
      this.windows.set(resourceId, w);
    }
    return w;
  }

  push(timeMs: number, samples: MetricInput[]) {
    for (const s of samples) {
      const w = this.get(s.resourceId);
      w.push(timeMs, s.netRxBps, s.netTxBps, s.memoryBytes, s.cpu);
      w.memLimit = s.memoryLimitBytes;
      w.diskUsed = s.diskUsedBytes;
      w.diskLimit = s.diskLimitBytes;
    }
    if (this.depth > 0) for (const s of samples) this.dirty.add(s.resourceId);
    else for (const s of samples) this.listeners.get(s.resourceId)?.forEach((f) => f());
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
