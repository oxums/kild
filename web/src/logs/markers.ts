// Log line markers: a [kild:…] tag a line starts with sets how it is drawn
// (docs/09-observability.md "Line markers"; Go: core/logmark). The server
// takes the tag out of the text and sends it as LogEntry.marker, so search,
// copy, share and export only ever see the text.
//
// A timed marker (step, estimated_wait, healthcheck) runs until the next line
// of the same stream and deployment: its end is that line's timestamp, so an
// old log shows each step's final duration instead of a running timer
// (like GitLab's section_start/section_end and Travis' travis_time, which
// derive a section's duration from timestamps in the log itself).
import type { LogEntry } from "@/live/logs";

/** Line colours, each a theme token (a custom theme re-tints them). */
export const MARKER_COLORS = {
  blue: "text-accent",
  red: "text-crashed",
  green: "text-live",
  yellow: "text-warning",
  purple: "text-ram",
  orange: "text-net-out",
  cyan: "text-term-cyan",
  pink: "text-term-pink",
  gray: "text-fg-subtle",
} as const;
export type MarkerColor = keyof typeof MARKER_COLORS;

export type Marker =
  | { kind: "color"; color: MarkerColor }
  | { kind: "step" }
  | { kind: "wait"; seconds: number }
  | { kind: "healthcheck"; left?: number; total?: number }
  | { kind: "killed" }
  | { kind: "done" } // finished work, such as a build: green, ends whatever still ran
  | { kind: "ci" }; // an external CI run's state: "label · status · url[ · job url]" (b/gl, b/fj)

const num = (s: string | undefined) => (s !== undefined && /^\d{1,9}(?:\.\d+)?$/.test(s) ? Number(s) : undefined); // core/logmark: the same rule

/** A marker value as the server sends it ("step", "estimated_wait:30", "healthcheck:240/300"…); undefined when unknown. */
export function parseMarker(m: string | undefined): Marker | undefined {
  if (!m) return undefined;
  const [name, arg] = m.split(/:(.*)/s, 2) as [string, string | undefined];
  switch (name) {
    case "step":
    case "killed":
    case "done":
    case "ci":
      return arg === undefined ? { kind: name } : undefined;
    case "estimated_wait": {
      const seconds = num(arg);
      return seconds === undefined ? undefined : { kind: "wait", seconds };
    }
    case "healthcheck": {
      if (arg === undefined) return { kind: "healthcheck" };
      const [l, t] = arg.split("/");
      const left = num(l);
      const total = t === undefined ? left : num(t);
      return left === undefined || total === undefined ? undefined : { kind: "healthcheck", left, total };
    }
  }
  return arg === undefined && Object.hasOwn(MARKER_COLORS, name) ? { kind: "color", color: name as MarkerColor } : undefined;
}

const cache = new WeakMap<LogEntry, Marker | null>();
/** The line's parsed marker, once per line. */
export function markerOf(l: LogEntry): Marker | undefined {
  if (!l.marker) return undefined;
  let m = cache.get(l);
  if (m === undefined) cache.set(l, (m = parseMarker(l.marker) ?? null));
  return m ?? undefined;
}

/** Splits a raw line into its marker and text, as the server does (the mock server uses it). */
export function splitMarker(raw: string): { marker?: string; text: string } {
  const m = /^\[kild:([^\]]*)\] ?/.exec(raw);
  return m && parseMarker(m[1]) ? { marker: m[1], text: raw.slice(m[0].length) } : { text: raw };
}

const timed = (m: Marker | undefined) => m?.kind === "step" || m?.kind === "wait" || m?.kind === "healthcheck";

/**
 * When each timed marker line ended: the time of the next line of its stream
 * and deployment, or of a "done" line of its deployment in any stream, else `ended` (the deployment is over), else Infinity (still
 * running). Lines without a timed marker are not in the map.
 */
export function markerEnds(lines: readonly LogEntry[], ended?: number): Map<LogEntry, number> {
  const ends = new Map<LogEntry, number>();
  const open = new Map<string, LogEntry>(); // the last line per stream, when it is timed
  for (const l of lines) {
    const key = `${l.deploymentId}\u0000${l.stream}`;
    const m = markerOf(l);
    for (const [k, p] of open) {
      if (k !== key && !(m?.kind === "done" && p.deploymentId === l.deploymentId)) continue;
      ends.set(p, Math.max(p.timeMs, l.timeMs));
      open.delete(k);
    }
    if (timed(m)) open.set(key, l);
  }
  for (const l of open.values()) ends.set(l, ended === undefined ? Infinity : Math.max(l.timeMs, ended));
  return ends;
}

/** A stopwatch: 0.4s, 12.3s, 1m 05s, 1h 02m. */
export function formatElapsed(ms: number): string {
  const s = Math.max(0, ms) / 1000;
  if (s < 60) return `${s.toFixed(1)}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${String(Math.floor(s % 60)).padStart(2, "0")}s`;
  return `${Math.floor(m / 60)}h ${String(m % 60).padStart(2, "0")}m`;
}

/** A countdown: whole seconds left, rounded up (5s, 1m 05s). */
export function formatLeft(ms: number): string {
  const s = Math.ceil(Math.max(0, ms) / 1000);
  return s < 60 ? `${s}s` : `${Math.floor(s / 60)}m ${String(s % 60).padStart(2, "0")}s`;
}

/** What a timed marker shows at `now`, given when its line started and ended (Infinity: running). */
export type MarkerState =
  | { show: "none" }
  | { show: "stopwatch"; ms: number; running: boolean }
  | { show: "countdown"; ms: number }
  | { show: "spinner" }
  | { show: "bar"; left: number; fraction: number };

export function markerState(m: Marker, start: number, end: number, now: number): MarkerState {
  const running = end === Infinity;
  const elapsed = Math.max(0, (running ? now : end) - start);
  switch (m.kind) {
    case "step":
      return { show: "stopwatch", ms: elapsed, running };
    case "wait": {
      if (!running) return { show: "none" };
      const left = m.seconds * 1000 - elapsed;
      return left > 0 ? { show: "countdown", ms: left } : { show: "spinner" };
    }
    case "healthcheck": {
      if (!running || m.left === undefined || !m.total) return { show: "none" };
      const left = Math.max(0, m.left * 1000 - elapsed);
      return { show: "bar", left, fraction: Math.min(1, left / (m.total * 1000)) };
    }
  }
  return { show: "none" };
}
