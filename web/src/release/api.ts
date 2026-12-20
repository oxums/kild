// Blue-green and canary releases REST seam (core/api/ops_release.go, D196).
// Same transport as envs. Live: rollout.updated on env.<id>.
import { enc, get, send } from "@/envs/api";

export type Strategy = "rolling" | "blue-green" | "canary";
export type RolloutState = "progressing" | "paused" | "waiting" | "promoting" | "aborting" | "done" | "aborted";
export type Verdict = "pass" | "fail" | "inconclusive";
export type ReleaseAction = "promote" | "promote-full" | "pause" | "resume" | "abort" | "switch" | "switch-back";

export interface ReleaseStep {
  /** Percent of new requests, 0.1 to 100. */
  weight: number;
  /** Seconds; ignored with approval. */
  duration?: number;
  approval?: boolean;
}

export interface AnalysisSpec {
  metric: "error_rate" | "latency" | "restarts" | "query";
  percentile?: number;
  query?: string;
  threshold?: number;
  max?: number;
  fromStep?: number;
}

export interface ReleaseConfig {
  strategy?: Strategy;
  steps?: ReleaseStep[];
  analysis?: AnalysisSpec[];
  onFailure?: "abort" | "pause";
  sticky?: boolean;
  header?: { name: string; value: string };
  blueGreen?: { keep?: number; autoSwitch?: boolean; preview?: boolean };
}

export interface MetricResult {
  metric: string;
  canary: number;
  stable: number;
  limit: number;
  verdict: Verdict;
  why?: string;
}

export interface AnalysisRun {
  at: string;
  step: number;
  results: MetricResult[];
  verdict: Verdict;
  why?: string;
}

export interface Rollout {
  id: string;
  projectId: string;
  environmentId: string;
  resourceId: string;
  stable: string;
  router?: string;
  cookie?: string;
  scale?: "proportional" | "full";
  strategy: "blue-green" | "canary";
  steps: ReleaseStep[];
  analysis?: AnalysisSpec[];
  onFailure: "abort" | "pause";
  header?: { name: string; value: string };
  keepSeconds?: number;
  replicas: number;
  canaryReplicas: number;
  state: RolloutState;
  step: number;
  advancing?: boolean;
  stepStart?: string;
  elapsedMs?: number;
  extendedMs?: number;
  weight: number;
  target: number;
  generation: number;
  deadline?: string;
  message: string;
  error?: string;
  runs?: AnalysisRun[];
  startedAt: string;
  switchedAt?: string;
  finishedAt?: string;
  reason?: string;
  by?: string;
  /** Only on REST answers; live events carry the bare rollout. */
  remainingMs?: number;
  serverTime?: number;
}

export interface StrategySupport {
  strategy: Strategy;
  available: boolean;
  reason?: string;
}

export interface ReleaseSupport {
  strategies: StrategySupport[];
  router?: string;
  maxSteps: number;
  minStepMs: number;
  notice: string;
}

export const rolloutKey = (depId: string) => ["rollout", depId] as const;
export const envRolloutsKey = (envId: string) => ["rollouts", envId] as const;
export const releaseSupportKey = (resId: string) => ["release-support", resId] as const;

export const releaseApi = {
  get: (depId: string) => get<Rollout>(`/v1/deployments/${enc(depId)}/rollout`),
  act: (depId: string, action: ReleaseAction) => send<Rollout>("POST", `/v1/deployments/${enc(depId)}/rollout/${action}`),
  envRollouts: async (envId: string) => {
    const list = (await get<Rollout[] | null>(`/v1/environments/${enc(envId)}/rollouts`)) ?? [];
    learnClock(list);
    return list;
  },
  support: (resId: string) => get<ReleaseSupport>(`/v1/resources/${enc(resId)}/release`),
};

/** A rollout that can still be acted on. */
export const running = (r: Rollout) => r.state !== "done" && r.state !== "aborted";

/** Which actions a rollout allows now, as the server decides them (core/deploy/release_drive.go act). */
export function allowed(r: Rollout): Set<ReleaseAction> {
  const out = new Set<ReleaseAction>();
  const live = r.state === "progressing" || r.state === "waiting" || r.state === "paused";
  const stoppable = running(r) && r.state !== "aborting";
  if (live || r.state === "promoting") out.add("promote-full");
  if (r.state === "progressing" || r.state === "waiting") out.add("pause");
  if (r.state === "paused") out.add("resume");
  if (r.strategy === "canary") {
    if (live) out.add("promote");
    if (stoppable) out.add("abort");
  } else if (r.step === 0) {
    if (live) out.add("switch");
    if (stoppable) out.add("abort");
  } else if (stoppable) out.add("switch-back");
  return out;
}

/** The two canary presets (Argo Rollouts' examples). */
export const PRESETS: { label: string; steps: ReleaseStep[] }[] = [
  { label: "5 → 25 → 50 → 100", steps: [{ weight: 5, duration: 600 }, { weight: 25, duration: 600 }, { weight: 50, duration: 600 }, { weight: 100, duration: 600 }] },
  { label: "10 → 50 → 100", steps: [{ weight: 10, duration: 600 }, { weight: 50, approval: true }, { weight: 100, duration: 600 }] },
];

export const pct = (permille: number) => `${Math.round(permille) / 10}%`;

/** Milliseconds the current timed step still has at `now` (server clock), as core/deploy Rollout.Remaining computes it; 0 when none. */
export function remainingAt(r: Rollout, now: number): number {
  if (!running(r) || (!r.stepStart && r.state !== "paused")) return 0;
  const s = r.steps[r.step];
  if (!s || s.approval) return 0;
  const total = (s.duration ?? 0) * 1000 + (r.extendedMs ?? 0);
  const elapsed = r.state === "paused" ? (r.elapsedMs ?? 0) : r.stepStart ? Math.max(now - Date.parse(r.stepStart), 0) : 0;
  return Math.max(total - elapsed, 0);
}

/** Server clock minus this one, learned from the last list (so countdowns hold whatever the local clock says). */
let skew = 0;
export const serverNow = () => Date.now() + skew;
export function learnClock(list: Rollout[]) {
  const t = list.find((r) => r.serverTime)?.serverTime;
  if (t) skew = t - Date.now();
}
