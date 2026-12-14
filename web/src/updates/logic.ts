// Pure helpers for the Updates screen (tested in logic.test.ts).
import type { UpdateState, UpdateStatus } from "./types";

/** A digest as the 12 characters `docker images` shows; a tag as is. */
export const showVersion = (v?: string) => (!v ? "" : v.startsWith("sha256:") ? v.slice(7, 19) : v);

export const STATUS_LABEL: Record<Exclude<UpdateStatus, "">, string> = {
  "up-to-date": "Up to date",
  available: "Update available",
  staged: "Ready to review",
  waiting: "Waiting",
  preparing: "Saving data",
  deploying: "Deploying",
  soaking: "Watching",
  "rolled-back": "Rolled back",
  failed: "Failed",
  skipped: "Skipped",
  error: "Check failed",
};

export const MODE_LABEL: Record<string, string> = { off: "Off", notify: "Notify", stage: "Review", auto: "Automatic" };
export const TRACK_LABEL: Record<string, string> = { digest: "digest", patch: "patch", minor: "minor", major: "major", pattern: "pattern" };
export const BEFORE_LABEL: Record<string, string> = { none: "nothing saved first", snapshot: "snapshot first", backup: "backup first", both: "snapshot and backup first" };

export type Tone = "live" | "building" | "crashed" | "idle" | "accent";
export const toneBg: Record<Tone, string> = { live: "bg-live", building: "bg-building", crashed: "bg-crashed", idle: "bg-old", accent: "bg-accent" };

export function statusTone(s: UpdateStatus): Tone {
  switch (s) {
    case "available":
    case "staged":
    case "waiting":
      return "accent";
    case "preparing":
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

/** Rolling out: the screen polls while true and Apply is off. */
export const inFlight = (u: Pick<UpdateState, "status">) => u.status === "preparing" || u.status === "deploying" || u.status === "soaking";

/** A newer version is known. */
export const hasUpdate = (u: Pick<UpdateState, "latest" | "current">) => !!u.latest && u.latest !== u.current;

/** Why Apply is unavailable, or false. */
export function cannotApply(u: UpdateState): string | false {
  if (inFlight(u)) return "An update is already rolling out";
  if (!u.latest) return "Not checked yet: check for an update first";
  if (u.latest === u.current) return "Already running the newest version its track allows";
  return false;
}

/** Applying needs a stronger confirmation: a database, or a new major version. */
export function riskyApply(u: Pick<UpdateState, "kind" | "current" | "latest" | "track">): string | false {
  const major = (v?: string) => /^v?(\d+)/.exec(v ?? "")?.[1];
  if (u.track !== "digest" && major(u.current) && major(u.latest) && major(u.current) !== major(u.latest)) return `This is a new major version (${showVersion(u.current)} → ${showVersion(u.latest)}): read its changelog for breaking changes.`;
  if (u.kind === "database") return "A new database version can change its data files; roll back may need the saved data.";
  return false;
}

/** Order: what needs a person first, then rolling out, then the rest by name. */
export function sortUpdates(list: UpdateState[]): UpdateState[] {
  const rank = (u: UpdateState) => (u.status === "failed" || u.status === "rolled-back" || u.status === "error" ? 0 : u.status === "staged" || u.status === "available" ? 1 : inFlight(u) || u.status === "waiting" ? 2 : 3);
  return [...list].sort((a, b) => rank(a) - rank(b) || a.name.localeCompare(b.name) || a.environmentId.localeCompare(b.environmentId));
}

/** Counts for the header summary. */
export function summarize(list: UpdateState[]) {
  return {
    attention: list.filter((u) => u.status === "failed" || u.status === "rolled-back" || u.status === "error").length,
    ready: list.filter((u) => u.status === "available" || u.status === "staged").length,
    rolling: list.filter((u) => inFlight(u) || u.status === "waiting").length,
  };
}
