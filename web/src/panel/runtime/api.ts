// The runtime REST seam (core/api/ops_files.go: cron and serverless). Live:
// plain fetch with the session cookie, an Idempotency-Key on every POST and
// problems mapped to the app's ApiError, so toasts show the server's what/why/fix.
// Mock (?mock=1): src/mock/runtime.ts, loaded on first use so the live bundle
// never carries it. Same shape as backups/api.ts.
// shortcut: hand-written while gen/openapi lags the server; swap for sdk.gen calls after `bun run gen:api`.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import type { Deployment } from "@/api/types";
import { bootMode } from "@/app/boot";

export type CronRunStatus = "running" | "succeeded" | "failed" | "timed_out" | "skipped" | "missed";

/** One run of a cron service (core/deploy CronRun). Live as `cron.run` on env.<id>: once when it starts, once when it ends. */
export interface CronRun {
  id: string;
  environmentId: string;
  resourceId: string;
  deploymentId: string;
  trigger: "schedule" | "manual";
  scheduledAt: string;
  startedAt?: string;
  finishedAt?: string;
  status: CronRunStatus;
  exitCode?: number;
  durationMs?: number;
  message?: string;
  /** Last lines of output (finished runs). */
  output?: string[];
}

/** GET /v1/resources/{id}/cron. */
export interface CronView {
  schedule: string;
  overlap: "skip" | "allow" | "replace";
  timeoutMs: number;
  /** The scheduled deployment; empty until one is active. */
  deploymentId?: string;
  /** Next firings, RFC 3339 UTC. */
  nextRuns: string[];
  /** Newest first. */
  runs: CronRun[];
}

export interface RuntimeApi {
  cron(resourceId: string): Promise<CronView>;
  /** Starts a manual run now (409 no_cron when nothing is scheduled or deployed). */
  runCron(resourceId: string): Promise<CronRun>;
  /** SIGTERM, then SIGKILL after deploy.stop.grace; the run is recorded as failed. */
  stopCronRun(resourceId: string, runId: string): Promise<void>;
  /** Puts the running deployment to sleep now (409 when not running). */
  sleep(resourceId: string): Promise<Deployment>;
  /** Wakes the sleeping deployment and answers once it serves (409 wake_failed). */
  wake(resourceId: string): Promise<Deployment>;
  /** Stops the serving deployment until Resume (409 when nothing runs). Requests get the router's "Paused" page. */
  pause(resourceId: string): Promise<Deployment>;
  /** Starts the paused deployment and answers once it serves (409 when not paused; 409 resume_failed). */
  resume(resourceId: string): Promise<Deployment>;
}

// ---- live ----

async function send<T>(path: string): Promise<T> {
  let res: Response;
  try {
    res = await fetch(path, {
      method: "POST",
      credentials: "include",
      headers: { Accept: "application/json, application/problem+json", "Content-Type": "application/json", "Idempotency-Key": crypto.randomUUID() },
      body: "{}",
    });
  } catch {
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
  return read<T>(res);
}

async function get<T>(path: string): Promise<T> {
  let res: Response;
  try {
    res = await fetch(path, { credentials: "include", headers: { Accept: "application/json, application/problem+json" } });
  } catch {
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
  return read<T>(res);
}

async function read<T>(res: Response): Promise<T> {
  if (res.ok) return (res.status === 204 ? undefined : await res.json()) as T;
  const text = await res.text();
  let problem: unknown = text;
  try {
    problem = JSON.parse(text);
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  throw toApiError(problem, res);
}

const enc = encodeURIComponent;

const live: RuntimeApi = {
  async cron(rid) {
    const v = await get<CronView>(`/v1/resources/${enc(rid)}/cron`);
    return { ...v, nextRuns: v.nextRuns ?? [], runs: v.runs ?? [] };
  },
  runCron: (rid) => send(`/v1/resources/${enc(rid)}/cron/run`),
  stopCronRun: (rid, run) => send(`/v1/resources/${enc(rid)}/cron/runs/${enc(run)}/stop`),
  sleep: (rid) => send(`/v1/resources/${enc(rid)}/sleep`),
  wake: (rid) => send(`/v1/resources/${enc(rid)}/wake`),
  pause: (rid) => send(`/v1/resources/${enc(rid)}/pause`),
  resume: (rid) => send(`/v1/resources/${enc(rid)}/resume`),
};

// ---- pick the backend ----

let override: RuntimeApi | null = null;
let mock: Promise<RuntimeApi> | null = null;
const backend = (): Promise<RuntimeApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/runtime").then((m) => m.mockRuntime())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setRuntimeApi(a: RuntimeApi | null) {
  override = a;
}

/** The runtime API: every method waits for the backend (live or mock) and calls it. */
export const runtime = new Proxy({} as RuntimeApi, {
  get: (_, k: keyof RuntimeApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as RuntimeApi;
