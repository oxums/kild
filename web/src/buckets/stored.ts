// The bucket card's three graphs: data in and out through the S3 gateway, and
// bytes stored. The server puts a bucket's sample in the environment metrics
// topic like a service's (netRxBps = in, netTxBps = out, diskUsedBytes = stored;
// core/api/ops_buckets.go bucketMetrics), so in and out come straight from
// metricsStore. MetricWindow keeps diskUsed only as its latest value, so this
// keeps a ring of stored bytes per bucket, fed from the same updates.
import type { Series } from "@/canvas/Sparklines";
import { MetricWindow, metricsStore } from "@/live/stores";

type Store = Pick<typeof metricsStore, "capacity" | "get" | "subscribe">;

const rings = new Map<string, MetricWindow>();

/** Takes the latest sample's stored bytes into the ring (kept in its `mem` column) if it is newer than the last one. */
export function record(ring: MetricWindow, live: MetricWindow): MetricWindow {
  const i = live.latest();
  if (i < 0) return ring;
  const t = live.t[i]!;
  const last = ring.latest();
  if (last >= 0 && t <= ring.t[last]!) return ring;
  ring.push(t, 0, 0, live.diskUsed, 0);
  return ring;
}

/** A copy of the ring at a new capacity, keeping the newest samples (ui.canvas.sparkline_window changed). */
export function resized(ring: MetricWindow, cap: number): MetricWindow {
  const next = new MetricWindow(cap);
  for (let k = Math.max(0, ring.count - cap); k < ring.count; k++) {
    const i = ring.at(k);
    next.push(ring.t[i]!, 0, 0, ring.mem[i]!, 0);
  }
  return next;
}

/** The stored-bytes ring of a bucket; recording starts on first use and runs for the session (one listener per bucket). */
export function storedWindow(id: string, store: Store = metricsStore): MetricWindow {
  let ring = rings.get(id);
  if (!ring) {
    rings.set(id, (ring = new MetricWindow(store.capacity)));
    const take = () => {
      let r = rings.get(id)!;
      if (r.cap !== store.capacity) rings.set(id, (r = resized(r, store.capacity)));
      record(r, store.get(id));
    };
    store.subscribe(id, take);
    take();
  } else if (ring.cap !== store.capacity) rings.set(id, (ring = resized(ring, store.capacity)));
  return ring;
}

/** For tests. */
export const resetStored = () => rings.clear();

/** Data in, data out, stored: the card's graphs, in the service card's style. */
export const bucketSeries: readonly Series[] = [
  { key: "netIn", color: "ui.color.net_in" },
  { key: "netOut", color: "ui.color.net_out" },
  { key: "mem", color: "ui.color.storage", window: (id) => storedWindow(id) },
];
