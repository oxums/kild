// Secret rotation REST seam (core/api/ops_rotation*.go, D205). Same transport
// as envs and release: session cookie, Idempotency-Key on POST, problems as
// ApiError with the server's what / why / fix. Types are written by hand like
// release/api.ts until the generated client has them. Live: rotation.updated
// on env.<id> (subject: run id, payload: the run); useRotationLive puts the
// run in place and refreshes the environment's secrets and histories.
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { queryClient } from "@/app/queryClient";
import { enc, get, send } from "@/envs/api";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { useResolvedSetting, useSettingDef } from "@/settings/store";
import { DEFAULT_INTERVALS, parseIntervals } from "./logic";

export type Rotator = "random" | "database" | "hook";
export type RunState = "running" | "waiting" | "succeeded" | "failed" | "rolled-back" | "cancelled";
export type RunStep = "create" | "set" | "test" | "switch" | "verify" | "finish" | "undo" | "rollback" | "done";

export interface RotationSettings {
  rotator?: Rotator;
  everyDays?: number;
  length?: number;
  database?: string;
  userVar?: string;
  hook?: string;
  baseLogin?: string;
  clone?: string;
  rotatedAt?: string;
}

export interface StepLog {
  step: string;
  state: "done" | "failed" | "waiting" | "info";
  message?: string;
  at: string;
}

export interface RunView {
  id: string;
  projectId: string;
  environmentId: string;
  owner: string;
  ownerName: string;
  name: string;
  rotator: Rotator;
  trigger: "manual" | "schedule";
  by: string;
  state: RunState;
  step: RunStep;
  waiting?: string;
  error?: string;
  warnings?: string[];
  cancelAsked?: boolean;
  database?: string;
  engine?: string;
  strategy?: "alternate" | "dual" | "copy" | "single";
  userVar?: string;
  login?: string;
  newLogin?: string;
  switchRevision?: number;
  dependents: string[];
  skipped?: string[];
  waves: string[][];
  wave: number;
  deployments?: Record<string, string>;
  waveAt?: string;
  switchedAt?: string;
  graceUntil?: string;
  oldUsers?: string[];
  steps: StepLog[];
  createdAt: string;
  updatedAt: string;
  finishedAt?: string;
}

export interface SecretView {
  owner: string;
  ownerName: string;
  name: string;
  since: string;
  atLeast?: boolean;
  ageDays: number;
  warn: boolean;
  warnDays: number;
  rotation?: RotationSettings;
  hookSecretSet?: boolean;
  nextDue?: string;
  deferred?: string;
  active?: RunView;
  last?: RunView;
}

export interface Plan {
  rotator: Rotator;
  dependents: string[];
  names: string[];
  waves: string[][];
  warnings: string[];
  busy?: string;
  active?: RunView;
}

export interface RotationInput {
  rotator: Rotator;
  everyDays?: number;
  length?: number;
  database?: string;
  userVar?: string;
  hook?: string;
  regenerateSecret?: boolean;
}

export interface Staged {
  changesetId: string;
  /** Only when a new signing secret was made: shown once. */
  hookSecret?: string;
}

/** Which variable: its owner (a resource id, or "shared") and name. */
export interface SecretRef {
  envId: string;
  owner: string;
  name: string;
}

export const rotationKey = {
  env: (envId: string) => ["rotation", envId] as const,
  /** Every sealed variable of the environment: one query feeds every row's badge. */
  secrets: (envId: string) => ["rotation", envId, "secrets"] as const,
  plan: (s: SecretRef, rotator: string) => ["rotation", s.envId, "plan", s.owner, s.name, rotator] as const,
  runs: (s: SecretRef) => ["rotation", s.envId, "runs", s.owner, s.name] as const,
  run: (id: string) => ["rotation-run", id] as const,
};

const varPath = (s: SecretRef, tail: string, extra = "") => {
  const q = new URLSearchParams(extra);
  if (s.owner !== "shared") q.set("resource", s.owner);
  const qs = q.toString();
  return `/v1/environments/${enc(s.envId)}/variables/${enc(s.name)}/${tail}${qs ? `?${qs}` : ""}`;
};

export const rotationApi = {
  secrets: async (envId: string) => (await get<SecretView[] | null>(`/v1/environments/${enc(envId)}/secrets`)) ?? [],
  plan: (s: SecretRef, rotator?: string) => get<Plan>(varPath(s, "rotation/plan", rotator ? `rotator=${enc(rotator)}` : "")),
  configure: (s: SecretRef, body: RotationInput) => send<Staged>("PUT", varPath(s, "rotation"), body),
  unconfigure: (s: SecretRef) => send<Staged>("DELETE", varPath(s, "rotation", "confirm=true")),
  rotate: (s: SecretRef, rotator?: Rotator) => send<RunView>("POST", varPath(s, "rotate"), { confirm: true, ...(rotator ? { rotator } : {}) }),
  runs: async (s: SecretRef) => (await get<RunView[] | null>(varPath(s, "rotations"))) ?? [],
  run: (id: string) => get<RunView>(`/v1/rotations/${enc(id)}`),
  cancel: (id: string) => send<RunView>("POST", `/v1/rotations/${enc(id)}/cancel`, { confirm: true }),
};

/** owner + name as one map key. */
export const secretKey = (owner: string, name: string) => `${owner}\u0000${name}`;

/** Keyed by owner + name, as a plain object so structural sharing keeps unchanged rows still. */
async function fetchSecrets(envId: string): Promise<Record<string, SecretView>> {
  const out: Record<string, SecretView> = {};
  for (const s of await rotationApi.secrets(envId)) out[secretKey(s.owner, s.name)] = s;
  return out;
}

const secretsQuery = (envId: string) => ({ queryKey: rotationKey.secrets(envId), queryFn: () => fetchSecrets(envId) });

/** One sealed variable's age and rotation, from the environment's single secrets query. */
export function useSecret(envId: string | undefined, owner: string, name: string) {
  const q = useQuery({ ...secretsQuery(envId ?? ""), enabled: !!envId, select: (all: Record<string, SecretView>) => all[secretKey(owner, name)] ?? null });
  return { secret: q.data ?? undefined, loaded: q.isSuccess, error: q.error };
}

/** The cached view, for menus that read synchronously. */
export function secretOf(envId: string, owner: string, name: string): SecretView | undefined {
  return queryClient.getQueryData<Record<string, SecretView>>(rotationKey.secrets(envId))?.[secretKey(owner, name)];
}

export const secretsLoaded = (envId: string) => queryClient.getQueryData(rotationKey.secrets(envId)) !== undefined;

/** A run, kept current by the live events (no polling). */
export function useRun(id: string | undefined, initial?: RunView) {
  return useQuery({ queryKey: rotationKey.run(id ?? ""), queryFn: () => rotationApi.run(id!), enabled: !!id, initialData: initial, staleTime: 5_000 }).data;
}

export function usePlan(s: SecretRef, rotator: string | undefined, enabled: boolean) {
  return useQuery({ queryKey: rotationKey.plan(s, rotator ?? ""), queryFn: () => rotationApi.plan(s, rotator), enabled, placeholderData: keepPreviousData, meta: { asks: true } });
}

export function useRuns(s: SecretRef, enabled = true) {
  return useQuery({ queryKey: rotationKey.runs(s), queryFn: () => rotationApi.runs(s), enabled });
}

/** Puts a run from an event or an answer in place and refreshes what it changes. */
export function putRun(r: RunView) {
  queryClient.setQueryData<RunView>(rotationKey.run(r.id), (old) => (old && old.updatedAt > r.updatedAt ? old : r));
  // cancelRefetch false: several mounted views hear the same event, one request goes out.
  void queryClient.invalidateQueries({ queryKey: rotationKey.env(r.environmentId) }, { cancelRefetch: false });
}

/** Mounted once (RotationHost): the open environment's rotation events. */
export function useRotationLive(envId: string | undefined) {
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    // Events missed while disconnected: read again.
    if (envId && status === "open" && was.current !== "open" && was.current !== "connecting") {
      void queryClient.invalidateQueries({ queryKey: rotationKey.env(envId) });
      void queryClient.invalidateQueries({ queryKey: ["rotation-run"] });
    }
    was.current = status;
  }, [status, envId]);
  useTopic(envId ? `env.${envId}` : null, (ev) => {
    if (ev.kind !== "rotation.updated") return;
    if (ev.payload.case === "json") putRun(parseJsonBytes<RunView>(ev.payload.value));
    else if (envId) void queryClient.invalidateQueries({ queryKey: rotationKey.env(envId) }, { cancelRefetch: false });
  });
}

/** ui.rotation.interval_presets in days; its default until the defs arrive or when nothing in it is valid. */
export function useIntervalPresets(): number[] {
  const r = useResolvedSetting("ui.rotation.interval_presets");
  const def = useSettingDef("ui.rotation.interval_presets");
  const text = r?.value !== undefined ? r.value : def?.default;
  return parseIntervals(typeof text === "string" ? text : DEFAULT_INTERVALS);
}
