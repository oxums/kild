// Automatic updates (core/autoupdate, API in core/api/ops_updates.go).
// P2's shape lives in @/cache/types (its mock implements it); this extends it.
import type { UpdateEvent as P2Event, UpdateState as P2State } from "@/cache/types";

export type UpdateMode = "off" | "notify" | "stage" | "auto";
export type UpdateSource = "image" | "template" | "base";
export type UpdateTrack = "digest" | "patch" | "minor" | "major" | "pattern";
export type UpdateBefore = "none" | "snapshot" | "backup" | "both";
export type UpdateStatus = "up-to-date" | "available" | "staged" | "waiting" | "preparing" | "deploying" | "soaking" | "rolled-back" | "failed" | "skipped" | "error" | "";

/** A snapshot or backup taken before an update. */
export interface Saved {
  kind: "snapshot" | "backup";
  id: string;
  resourceId: string;
  name?: string;
  state: "done" | "pending" | "failed";
  error?: string;
}

export interface UpdateEvent extends Omit<P2Event, "action"> {
  action: P2Event["action"] | "waiting" | "preparing" | "restored";
  changelog?: string;
  saved?: Saved[];
}

export interface UpdateState extends Omit<P2State, "status" | "history" | "mode"> {
  mode: UpdateMode;
  status: UpdateStatus;
  kind?: string;
  follow?: string;
  source?: UpdateSource;
  track?: UpdateTrack;
  window?: string;
  before?: UpdateBefore;
  latestImage?: string;
  changelog?: string;
  targetImage?: string;
  fromImage?: string;
  changesetId?: string;
  saved?: Saved[] | null;
  waiting?: string;
  windowOpens?: string;
  preparedAt?: string;
  history: UpdateEvent[] | null;
}
