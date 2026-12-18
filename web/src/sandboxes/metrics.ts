// Pure logic of a sandbox's Metrics tab: the history from
// GET /v1/sandboxes/{id}/metrics plus the live tail from env.<id>.metrics,
// trimmed to the chosen range, and what the tab says in each state.
import type { Sandbox } from "./api";

/** Columns of a sandbox's metrics, oldest first. */
export interface SbSeries {
  t: number[];
  cpu: number[];
  mem: number[];
  rx: number[];
  tx: number[];
  ioRead: number[];
  ioWrite: number[];
  pids: number[];
}

export type SbSample = { t: number; cpu: number; mem: number; rx: number; tx: number; ioRead: number; ioWrite: number; pids: number };

const COLS = ["cpu", "mem", "rx", "tx", "ioRead", "ioWrite", "pids"] as const;

export const emptySeries = (): SbSeries => ({ t: [], cpu: [], mem: [], rx: [], tx: [], ioRead: [], ioWrite: [], pids: [] });

/** The API's arrays may be null; a column shorter than t is padded with 0. */
export function fromApi(m: { t: number[] | null } & Partial<Record<(typeof COLS)[number], number[] | null>>): SbSeries {
  const t = m.t ?? [];
  const out = emptySeries();
  out.t = [...t];
  for (const c of COLS) out[c] = t.map((_, i) => m[c]?.[i] ?? 0);
  return out;
}

/** Adds a live sample after the last point; older or equal times are dropped. */
export function append(s: SbSeries, x: SbSample): SbSeries {
  if (x.t <= (s.t.at(-1) ?? -Infinity)) return s;
  const out = { ...s, t: [...s.t, x.t] };
  for (const c of COLS) out[c] = [...s[c], x[c]];
  return out;
}

/** History then tail, keeping the points within rangeMs of the newest. */
export function windowed(base: SbSeries, tail: SbSeries, rangeMs: number): SbSeries {
  let all = base;
  for (let i = 0; i < tail.t.length; i++) all = append(all, { t: tail.t[i]!, cpu: tail.cpu[i]!, mem: tail.mem[i]!, rx: tail.rx[i]!, tx: tail.tx[i]!, ioRead: tail.ioRead[i]!, ioWrite: tail.ioWrite[i]!, pids: tail.pids[i]! });
  const from = (all.t.at(-1) ?? 0) - rangeMs;
  const k = all.t.findIndex((t) => t >= from);
  if (k <= 0) return all;
  const out = { ...all, t: all.t.slice(k) };
  for (const c of COLS) out[c] = all[c].slice(k);
  return out;
}

/** Share of the limit in use, 0..1 (0 when there is no limit). */
export const share = (used: number, limit: number) => (limit > 0 ? Math.min(1, Math.max(0, used / limit)) : 0);

/** What the tab shows for a sandbox's state: live charts, or why there are none. */
export type MetricsView =
  | { kind: "live" }
  | { kind: "booting" }
  | { kind: "busy"; text: string }
  | { kind: "paused" }
  | { kind: "gone"; title: string; text: string };

export function metricsView(s: Pick<Sandbox, "state" | "message">): MetricsView {
  switch (s.state) {
    case "running":
      return { kind: "live" };
    case "creating":
      return { kind: "booting" };
    case "paused":
      return { kind: "paused" };
    case "pausing":
      return { kind: "busy", text: "Saving its memory and files…" };
    case "resuming":
      return { kind: "busy", text: "Restoring its memory and files…" };
    case "failed":
      return { kind: "gone", title: "It failed to start", text: s.message || "Nothing runs, so there is nothing to measure. Delete it and create another." };
    default:
      return { kind: "gone", title: "It stopped", text: s.message || "Nothing runs, so there is nothing to measure. Delete it and create another." };
  }
}
