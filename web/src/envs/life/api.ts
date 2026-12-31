// envlife REST seam: environment history, lifetimes, sleep schedules and
// database branching (core/api/ops_envs_{history,lifetime,sleep,branch}.go).
// Same transport as the other environment dialogs (../api: session cookie,
// Idempotency-Key, problems as ApiError with what/why/fix). The history has demo
// data (?mock=1), with the past in ../travel/mock.ts.
import type { Environment } from "@/api/types";
import { backendOf } from "@/traces/http";
import { enc, get, send, type DocumentDiff } from "../api";

// ---- history ----

export interface HistoryEntry {
  number: number;
  message?: string;
  authorId?: string;
  author?: string;
  createdAt: string;
  head?: boolean;
}

export interface HistoryPage {
  items: HistoryEntry[];
  next?: string;
  head: number;
}

export type VarMark = "same" | "changed" | "gone";

export interface PastResource {
  kind: string;
  name: string;
  variables?: Record<
    string,
    { value?: string; sealed?: boolean; secretRef?: string }
  >;
}

export interface Deployment {
  id: string;
  resourceId: string;
  revision: number;
  state: string;
  createdAt: string;
  message?: string;
}

export interface HistoryPoint {
  revision: HistoryEntry;
  document: {
    resources: Record<string, PastResource>;
    sharedVariables?: Record<string, { value?: string }>;
  };
  marks: Record<string, Record<string, VarMark>>;
  positions: Record<string, { x: number; y: number }>;
  deployments: Record<string, Deployment>;
  diff: DocumentDiff;
}

export interface RestorePlan {
  revision: number;
  diff: DocumentDiff;
  removes: string[];
  /** Gets a volume that it had then and does not have today, with what is in it. */
  swapped: string[];
  /** Comes back, maybe without its old data: that is not in the settings of today. */
  empty: string[];
}

// ---- lifetimes ----

export type LifetimeMode = "fixed" | "idle";
export type ExpireAction = "sleep" | "delete";
export type LifeState = "" | "expired" | "backing_up" | "deleting" | "blocked";

export interface Lifetime {
  environmentId: string;
  mode: LifetimeMode;
  days: number;
  action: ExpireAction;
  finalBackup: boolean;
  expiresAt?: string;
  extendedAt?: string;
  warnedAt?: string;
  expiredAt?: string;
  state: LifeState;
  backups?: string[];
  note?: string;
  default?: boolean;
  off?: boolean;
}

export interface DeleteItem {
  id?: string;
  name: string;
  kind: string;
  data: boolean;
}

export interface LifetimeView {
  lifetime?: Lifetime;
  deadline?: string;
  lastActivity?: string;
  protected: boolean;
  preview: boolean;
  prDefault: { days: number; action: ExpireAction };
  extendDays: number;
  deletes: DeleteItem[];
}

export interface LifetimeInput {
  mode: LifetimeMode;
  days: number;
  action: ExpireAction;
  finalBackup: boolean;
  confirm?: string;
}

// ---- sleep schedules ----

export type Day = "sun" | "mon" | "tue" | "wed" | "thu" | "fri" | "sat";
export const DAYS: Day[] = ["mon", "tue", "wed", "thu", "fri", "sat", "sun"];

export interface Window {
  days: Day[];
  wake: string;
  sleep: string;
}

export interface SleepSchedule {
  environmentId: string;
  enabled: boolean;
  timeZone: string;
  windows: Window[];
  exclude: string[];
  wakeOnRequest: string[];
  wakeUntil?: string;
  asleep: boolean;
  changedAt?: string;
  lastError?: string;
}

export interface SleepView {
  schedule: SleepSchedule;
  awake: boolean;
  nextChange?: string;
  sleeping: number;
}

export type SleepInput = Pick<
  SleepSchedule,
  "enabled" | "timeZone" | "windows" | "exclude" | "wakeOnRequest"
>;

// ---- branching ----

export interface BranchPolicy {
  projectId: string;
  database: string;
  enabled: boolean;
  sourceEnvironmentId?: string;
  maxSnapshotAgeMinutes: number;
  hook?: string;
  rotateCredentials?: boolean;
}

export interface BranchingView {
  policies: BranchPolicy[];
  databases: { name: string; environments: string[] }[];
}

export type BranchMethod = "snapshot" | "dump" | "unavailable";

export interface BranchItem {
  name: string;
  sourceId: string;
  targetId: string;
  method: BranchMethod;
  reason?: string;
  snapshot?: string;
  rotate: boolean;
  hook: boolean;
  volume?: string;
  restoreId?: string;
  backupId?: string;
}

export interface BranchPlan {
  from: Environment;
  to: Environment;
  databases: BranchItem[];
}

// ---- query keys ----

export const lifeKeys = {
  history: (envId: string) => ["env-history", envId] as const,
  point: (envId: string, n: number) => ["env-history", envId, n] as const,
  restorePlan: (envId: string, n: number) =>
    ["env-history-restore", envId, n] as const,
  lifetime: (envId: string) => ["env-lifetime", envId] as const,
  sleep: (envId: string) => ["env-sleep", envId] as const,
  branching: (projectId: string) => ["branching", projectId] as const,
  branchPlan: (envId: string, from: string) =>
    ["branch-plan", envId, from] as const,
};

// ---- calls ----

const e = (id: string) => `/v1/environments/${enc(id)}`;

export interface HistoryApi {
  history(envId: string, after?: string): Promise<HistoryPage>;
  point(envId: string, n: number): Promise<HistoryPoint>;
  /** to: 0 or nothing is now. */
  compare(envId: string, from: number, to?: number): Promise<DocumentDiff>;
  restorePlan(envId: string, n: number): Promise<RestorePlan>;
  restore(envId: string, n: number, confirm?: string): Promise<unknown>;
}

const past = backendOf<HistoryApi>(
  {
    history: (envId, after) =>
      get(
        `${e(envId)}/history?limit=100${after ? `&after=${enc(after)}` : ""}`,
      ),
    point: (envId, n) => get(`${e(envId)}/history/${n}?contents=false`),
    compare: (envId, from, to = 0) =>
      get(`${e(envId)}/history/compare?from=${from}&to=${to}`),
    restorePlan: (envId, n) => get(`${e(envId)}/history/${n}/restore`),
    restore: (envId, n, confirm) =>
      send("POST", `${e(envId)}/history/${n}/restore`, { confirm }),
  },
  () => import("../travel/mock").then((m) => m.mockHistory()),
);
/** Tests: replace the backend of the history. */
export const setHistoryApi = past.setOverride;

export const lifeApi = {
  history: (envId: string, after?: string) => past.api.history(envId, after),
  point: (envId: string, n: number) => past.api.point(envId, n),
  compare: (envId: string, from: number, to = 0) =>
    past.api.compare(envId, from, to),
  restorePlan: (envId: string, n: number) => past.api.restorePlan(envId, n),
  restore: (envId: string, n: number, confirm?: string) =>
    past.api.restore(envId, n, confirm),

  lifetime: (envId: string) => get<LifetimeView>(`${e(envId)}/lifetime`),
  setLifetime: (envId: string, input: LifetimeInput) =>
    send<LifetimeView>("PUT", `${e(envId)}/lifetime`, input),
  removeLifetime: (envId: string) =>
    send<LifetimeView>("DELETE", `${e(envId)}/lifetime`),
  extend: (envId: string, days?: number) =>
    send<LifetimeView>("POST", `${e(envId)}/lifetime/extend`, {
      days: days ?? 0,
    }),
  expireNow: (envId: string, confirm?: string) =>
    send<LifetimeView>("POST", `${e(envId)}/lifetime/expire`, { confirm }),

  sleep: (envId: string) => get<SleepView>(`${e(envId)}/sleep-schedule`),
  setSleep: (envId: string, input: SleepInput) =>
    send<SleepView>("PUT", `${e(envId)}/sleep-schedule`, input),
  wake: (envId: string, hours?: number) =>
    send<SleepView>("POST", `${e(envId)}/wake`, { hours: hours ?? 0 }),
  sleepNow: (envId: string) => send<SleepView>("POST", `${e(envId)}/sleep`),

  branching: (projectId: string) =>
    get<BranchingView>(`/v1/projects/${enc(projectId)}/branching`),
  setPolicy: (
    projectId: string,
    p: Omit<BranchPolicy, "projectId" | "database"> & { database: string },
  ) =>
    send<BranchingView>(
      "PUT",
      `/v1/projects/${enc(projectId)}/branching/${enc(p.database)}`,
      p,
    ),
  branchPlan: (envId: string, from: string) =>
    get<BranchPlan>(`${e(envId)}/branch?from=${enc(from)}`),
  branch: (envId: string, from: string, databases: string[], confirm: string) =>
    send<BranchPlan>("POST", `${e(envId)}/branch`, {
      from,
      databases,
      confirm,
    }),
};
