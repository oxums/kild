// Self-update shapes: GET /v1/admin/update (core/update.Status and friends).

export type Channel = "stable" | "beta" | "nightly";
export type Phase = "running" | "done" | "failed" | "rolled_back";
export type Step = "preflight" | "download" | "verify" | "stage" | "backup" | "swap" | "server" | "agent" | "rollback" | "done";

/** core/update.Error: what happened, why, and how to fix it. */
export interface UpdateError {
  code: string;
  what: string;
  why?: string;
  fix?: string;
}

export interface Release {
  version: string;
  channel: Channel;
  notes?: string;
  url?: string;
  published?: string;
}

export interface LogLine {
  at: string;
  step: Step;
  msg: string;
  warn?: boolean;
}

export interface Run {
  id: string;
  action: "update" | "rollback";
  from: string;
  to?: string;
  step: Step;
  phase: Phase;
  requestedBy?: string;
  startedAt: string;
  updatedAt: string;
  finishedAt?: string;
  progress?: { done: number; total?: number };
  snapshot?: string;
  signature?: "verified" | "unchecked" | "off";
  serverHealthy?: boolean;
  agentRestarted?: boolean;
  log: LogLine[];
  error?: UpdateError;
}

export interface Summary {
  id: string;
  action: "update" | "rollback";
  from: string;
  to?: string;
  phase: Phase;
  requestedBy?: string;
  startedAt: string;
  finishedAt?: string;
  snapshot?: string;
  error?: UpdateError;
}

export interface Pending {
  id: string;
  action: "update" | "rollback";
  version?: string;
  restoreDatabase?: boolean;
  requestedBy: string;
  at: string;
}

export interface UpdateStatus {
  current: string;
  channel: Channel;
  checkEnabled: boolean;
  checkedAt?: string;
  nextCheck?: string;
  latest?: Release;
  available: boolean;
  checkError?: UpdateError;
  pending?: Pending;
  run?: Run;
  stale?: boolean;
  history: Summary[];
  dashboard: { enabled: boolean; unit?: string; reason?: UpdateError };
  source: string;
  signature: "auto" | "require" | "off";
}
