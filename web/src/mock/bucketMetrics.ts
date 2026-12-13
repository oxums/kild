// Synthetic samples for a bucket, shaped like the server's (core/api/ops_buckets.go
// bucketMetrics): rx = data in through the S3 gateway, tx = data out, diskUsed =
// bytes stored, diskLimit = its max size (0: none). Traffic is an OU process in
// log space with Poisson bursts (same model as metrics.ts); part of what comes
// in stays, so stored bytes grow slowly from what the mock bucket really holds.
import type { Resource } from "@/api/types";
import { ou, type Sample } from "./metrics";

interface Gen {
  net: number;
  burst: number;
  /** Bytes added on top of the real objects since the mock started. */
  grown: number;
}

const gens = new Map<string, Gen>();

/** One step of dt seconds for a bucket that holds `held` bytes of real (mock) objects. */
export function bucketSample(r: Resource, held: number, dt: number): Sample {
  let g = gens.get(r.id);
  if (!g) gens.set(r.id, (g = { net: 0, burst: 0, grown: 0 }));
  g.net = ou(g.net, 0, 0.25, 0.3, dt);
  if (Math.random() < 0.03 * dt) g.burst += 2 + Math.random() * 10;
  g.burst *= Math.exp(-dt / 5);
  const rx = 25_000 * Math.exp(g.net) * (0.3 + g.burst) * (0.85 + Math.random() * 0.3);
  const tx = 90_000 * Math.exp(g.net * 0.7) * (0.6 + g.burst * 0.5) * (0.85 + Math.random() * 0.3);
  g.grown += rx * dt * 0.05;
  const max = Number((r.config as { maxBytes?: number } | undefined)?.maxBytes ?? 0) || 0;
  const stored = held + g.grown;
  return { cpu: 0, mem: 0, memLimit: 0, rx, tx, diskUsed: max > 0 ? Math.min(max, stored) : stored, diskLimit: max };
}
