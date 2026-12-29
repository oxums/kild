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

/** What it is called while it runs: an image Kild built is sent to where it is needed, any other is pulled. */
const verb = (p: ImagePull) => (p.to ? "Sending" : "Pulling");

/** The canvas card's status label while it pulls: "Pulling 42%", "Sending 42%", "Extracting…"; undefined when not pulling. */
export function pullStatusLabel(p: ImagePull | undefined): string | undefined {
  if (!pullActive(p)) return undefined;
  if (p.phase === "extracting") return "Extracting…";
  const f = pullFraction(p);
  return f === undefined ? `${verb(p)}…` : `${verb(p)} ${pullPercent(f, false)}%`;
}

/** The card's title, of a pull that has not failed. */
export const pullTitle = (p: ImagePull) => (p.phase === "done" ? (p.to ? "Sent" : "Pulled") : p.phase === "extracting" ? "Extracting" : verb(p));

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
  stalled: "The download stalled",
  network: "Can't reach the registry",
  tls: "The registry's certificate isn't trusted",
  other: "The pull failed",
};

export const failureTitle = (p: ImagePull) => failures[p.reason ?? "other"] ?? failures.other;

/**
 * Whether the card shows: while pulling and on failure (until the sheet closes). A success seen
 * live lingers a moment (the card times that itself: server and browser clocks may differ). An
 * image already on the server never shows one; the deploy log says so. The same for one that did
 * not get here from the machine that built it (it has no name then): the build log says why.
 */
export const pullVisible = (p: ImagePull | undefined): p is ImagePull => !!p && !p.cached && (p.phase === "failed" ? !!p.image : pullActive(p));

// ---- a starting sandbox (D150): the trace spinner and one line under it ----

/**
 * The trace spinner's bar while a sandbox pulls (0–1). Only while downloading with every layer
 * size known: a total that still grows would move the bar backwards, which reads as slowest
 * (Harrison et al., UIST 2007). Undefined: the spinner spins (resolving, extracting, starting).
 */
export function bootProgress(p: ImagePull | undefined): number | undefined {
  if (!p || p.cached || p.phase !== "downloading" || p.layersUnknown > 0 || p.totalBytes <= 0) return undefined;
  return Math.min(1, p.doneBytes / p.totalBytes);
}

const SI = ["B", "kB", "MB", "GB", "TB"];
const siUnit = (n: number) => (n >= 1 ? Math.min(SI.length - 1, Math.floor(Math.log10(n) / 3)) : 0);
const siNum = (n: number, i: number) => {
  const v = n / 1000 ** i;
  return String(i === 0 || v >= 10 ? Math.round(v) : +v.toFixed(1));
};

/** Downloaded and total in the total's unit, as registries count (decimal): "142/380 MB", "0.8/1.2 GB". */
export function pullPair(done: number, total: number, atLeast = false): string {
  const i = siUnit(total);
  return `${siNum(done, i)}/${atLeast ? "≥" : ""}${siNum(total, i)} ${SI[i]}`;
}

/** What a starting sandbox does now: "142/380 MB · 12 MB/s", "Extracting…", "Starting…". */
export function bootLabel(p: ImagePull | undefined): string {
  if (!p || p.cached || p.phase === "done" || p.phase === "failed") return "Starting…";
  if (p.phase === "extracting") return "Extracting…";
  if (p.phase === "resolving" || p.totalBytes <= 0) return "Pulling the image…";
  const speed = p.bytesPerSec >= 1 ? ` · ${siNum(p.bytesPerSec, siUnit(p.bytesPerSec))} ${SI[siUnit(p.bytesPerSec)]}/s` : "";
  return pullPair(p.doneBytes, p.totalBytes, p.layersUnknown > 0) + speed;
}

/** "40 ms", "1.4 s", "38 s", "2m 05s": how long a start took. */
export function bootTime(ms: number): string {
  if (ms < 100) return `${Math.round(ms)} ms`;
  return ms < 10_000 ? `${(ms / 1000).toFixed(1)} s` : ms < 60_000 ? `${Math.round(ms / 1000)} s` : duration(ms);
}
