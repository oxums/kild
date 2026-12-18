// Pure helpers for the cache screens (tested in logic.test.ts).
import type { CacheProjectUsage, ImagePruneProgress, MirrorStats, UpdateState, UpdateStatus } from "./types";

export type HitTone = "good" | "fair" | "poor" | "none";

/** Green at or above `good` percent, amber below, red under a third of it; "none" with no builds. */
export function hitTone(rate: number, builds: number, good: number): HitTone {
  if (!builds) return "none";
  const pct = rate * 100;
  return pct >= good ? "good" : pct >= good / 3 ? "fair" : "poor";
}

export const hitColor: Record<HitTone, string> = { good: "bg-live", fair: "bg-warning", poor: "bg-crashed", none: "bg-old" };

/** A running prune's whole percent: by bytes, by images when no size is known. Holds 99 until it is done (a bar that sits at 100% looks stuck). */
export function prunePct(p: Pick<ImagePruneProgress, "done" | "total" | "doneBytes" | "totalBytes">): number {
  const f = p.totalBytes > 0 ? p.doneBytes / p.totalBytes : p.total > 0 ? p.done / p.total : 0;
  return Math.max(0, Math.min(99, Math.floor(f * 100)));
}

/** Share of mirror requests answered without fetching content upstream. */
export function mirrorHitRate(s: MirrorStats): number {
  const served = s.hits + s.revalidations + s.stale;
  const total = served + s.misses;
  return total ? served / total : 0;
}

/** sha256:abcdef… → abcdef12 (the 12-character form `docker images` shows). */
export const shortDigest = (d?: string) => (d ? d.replace(/^sha256:/, "").slice(0, 12) : "");

export const UPDATE_LABEL: Record<Exclude<UpdateStatus, "">, string> = {
  "up-to-date": "Up to date",
  available: "Update available",
  staged: "Staged",
  deploying: "Deploying",
  soaking: "Watching",
  "rolled-back": "Rolled back",
  failed: "Failed",
  skipped: "Skipped",
  error: "Check failed",
};

export type Tone = "live" | "building" | "crashed" | "idle" | "accent";
export const toneBg: Record<Tone, string> = { live: "bg-live", building: "bg-building", crashed: "bg-crashed", idle: "bg-old", accent: "bg-accent" };
export function updateTone(s: UpdateStatus): Tone {
  switch (s) {
    case "available":
    case "staged":
      return "accent";
    case "deploying":
    case "soaking":
      return "building";
    case "rolled-back":
    case "failed":
    case "error":
      return "crashed";
    case "up-to-date":
      return "live";
    default:
      return "idle";
  }
}

/** Following a deploy: the screen polls while true. */
export const updateBusy = (u: Pick<UpdateState, "status">) => u.status === "deploying" || u.status === "soaking";

/** Why Apply is unavailable, or false. */
export function cannotApply(u: UpdateState): string | false {
  if (updateBusy(u)) return "An update is already rolling out";
  if (!u.latest) return "Not checked yet: check for an update first";
  if (u.latest === u.current) return "Already running the newest image";
  return false;
}

/** Projects with the largest first; a project's services the same way. */
export function sortUsage(ps: CacheProjectUsage[]): CacheProjectUsage[] {
  return [...ps].sort((a, b) => b.bytes - a.bytes || a.name.localeCompare(b.name)).map((p) => ({ ...p, services: [...(p.services ?? [])].sort((a, b) => b.bytes - a.bytes || a.name.localeCompare(b.name)) }));
}

/** Percent of the project's cap used (0 when uncapped), clamped 0..100. */
export const capPct = (p: Pick<CacheProjectUsage, "bytes" | "maxBytes">) => (p.maxBytes > 0 ? Math.min(100, (p.bytes / p.maxBytes) * 100) : 0);
