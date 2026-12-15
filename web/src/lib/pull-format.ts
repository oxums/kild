// What the image pull card and the canvas status line say about a pull (D83).
import type { ImagePull, PullLayerStatus } from "@/api/types";
import { bytes, duration, rate } from "./format";

export const pullActive = (p: ImagePull | undefined): p is ImagePull =>
  !!p && (p.phase === "resolving" || p.phase === "downloading" || p.phase === "extracting");

/** Share downloaded (0–1); undefined while no layer size is known (the bar is indeterminate). */
export function pullFraction(p: ImagePull): number | undefined {
  if (p.phase === "done" || p.phase === "extracting") return 1;
  if (p.totalBytes <= 0) return undefined;
  return Math.min(1, p.doneBytes / p.totalBytes);
}

/** Whole percent, never 100 before the pull is done (a bar at 100% that keeps going reads as stuck). */
export function pullPercent(fraction: number, done: boolean): number {
  return done ? 100 : Math.min(99, Math.floor(fraction * 100));
}

/** The canvas card's status label while it pulls: "Pulling 42%", "Extracting…"; undefined when not pulling. */
export function pullStatusLabel(p: ImagePull | undefined): string | undefined {
  if (!pullActive(p)) return undefined;
  if (p.phase === "extracting") return "Extracting…";
  const f = pullFraction(p);
  return f === undefined ? "Pulling…" : `Pulling ${pullPercent(f, false)}%`;
}

/** "640mb of 1.6gb"; "≥" while some layer sizes are still unknown. */
export function pullSize(p: ImagePull): string {
  return `${bytes(p.doneBytes, 1)} of ${p.layersUnknown > 0 ? "≥" : ""}${bytes(p.totalBytes, 1)}`;
}

export const pullSpeed = (p: ImagePull) => (p.bytesPerSec >= 1 ? rate(p.bytesPerSec) : undefined);

/**
 * Time left, coarsened so it does not flicker every tick: to 5 s under a minute, 10 s under
 * ten minutes, then whole minutes; rounded up, so it rather finishes early than late.
 */
export function etaLabel(ms: number): string | undefined {
  if (!(ms >= 0) || !Number.isFinite(ms)) return undefined;
  if (ms < 5000) return "a few seconds left";
  const step = ms < 60_000 ? 5000 : ms < 600_000 ? 10_000 : 60_000;
  return `${duration(Math.ceil(ms / step) * step)} left`;
}

export const layerLabel: Record<PullLayerStatus, string> = {
  waiting: "Waiting",
  downloading: "Downloading",
  verifying: "Verifying",
  downloaded: "Downloaded",
  extracting: "Extracting",
  done: "Done",
  exists: "Already here",
};

/** A layer's own bar (0–1), undefined while its size is unknown. Extracting shows extraction progress. */
export function layerFraction(l: ImagePull["layers"][number]): number | undefined {
  switch (l.status) {
    case "waiting":
      return 0;
    case "downloading":
    case "extracting":
      return l.total > 0 ? Math.min(1, l.current / l.total) : undefined;
    default:
      return 1;
  }
}

/** "9 of 12 layers" done (or already here). */
export function layersDone(p: ImagePull): string {
  const n = p.layers.filter((l) => l.status === "done" || l.status === "exists").length;
  return `${n} of ${p.layers.length} layer${p.layers.length === 1 ? "" : "s"}`;
}

const failures: Record<NonNullable<ImagePull["reason"]>, string> = {
  auth: "The registry refused access",
  not_found: "Image not found",
  platform: "No build for this server's architecture",
  rate_limit: "The registry rate-limited the pull",
  no_space: "Out of disk space",
  network: "Can't reach the registry",
  tls: "The registry's certificate isn't trusted",
  other: "The pull failed",
};

export const failureTitle = (p: ImagePull) => failures[p.reason ?? "other"] ?? failures.other;

/**
 * Whether the card shows: while pulling and on failure (until the sheet closes). A success seen
 * live lingers a moment (the card times that itself: server and browser clocks may differ). An
 * image already on the server never shows one; the deploy log says so.
 */
export const pullVisible = (p: ImagePull | undefined): p is ImagePull => !!p && !p.cached && (p.phase === "failed" || pullActive(p));
