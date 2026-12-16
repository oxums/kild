// Platform feature flags (core/flags, core/api/ops_flags.go, D100): flags are
// declared in code; each has an instance value and, when per-project, a
// project override. Mock (?mock=1): ./mock.ts.
// shortcut: hand-written fetch while gen/openapi lags the server; swap for sdk.gen calls after `just gen`.
import { bootMode } from "@/app/boot";
import { call } from "@/components/api";

export type Stage = "experimental" | "beta" | "stable";

export interface Flag {
  key: string;
  title: string;
  description?: string;
  stage: Stage;
  default: boolean;
  /** A project may override the instance value. */
  perProject: boolean;
  /** The instance's value. */
  instance: boolean;
  /** Env var or file that fixes the instance value. */
  locked?: string;
  /** The project's own override, when it has one. */
  project?: boolean;
  /** What applies: the project's value when asked for one, else the instance's. */
  enabled: boolean;
  source: "default" | "file" | "env" | "override";
}

export interface FlagsApi {
  list(projectId?: string): Promise<Flag[]>;
  set(key: string, enabled: boolean, projectId?: string): Promise<Flag>;
  reset(key: string, projectId?: string): Promise<Flag>;
}

const enc = encodeURIComponent;
const live: FlagsApi = {
  list: async (pid) => (await call<{ items: Flag[] | null }>("GET", `/v1/flags${pid ? `?projectId=${enc(pid)}` : ""}`)).items ?? [],
  set: (key, enabled, projectId) => call("PUT", `/v1/flags/${enc(key)}`, { enabled, projectId }),
  reset: (key, pid) => call("DELETE", `/v1/flags/${enc(key)}${pid ? `?projectId=${enc(pid)}` : ""}`),
};

let override: FlagsApi | null = null;
let mock: Promise<FlagsApi> | null = null;
const backend = (): Promise<FlagsApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("./mock").then((m) => m.mockFlags())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setFlagsApi(a: FlagsApi | null) {
  override = a;
}

export const flagsApi = new Proxy({} as FlagsApi, {
  get: (_, k: keyof FlagsApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as FlagsApi;

export const flagsKey = (projectId?: string) => ["flags", projectId ?? ""] as const;

/** Where the value shown comes from, in words. */
export function flagSource(f: Flag, projectId?: string): string {
  if (projectId && f.project !== undefined) return "Set for this project";
  if (f.locked) return `Fixed by ${f.locked}`;
  if (f.source === "override") return projectId ? "Inherited from the instance" : "Set for the instance";
  if (f.source === "env" || f.source === "file") return `From the ${f.source === "env" ? "environment" : "config file"}`;
  return "Default";
}

/** The CLI line that does the same, for Copy command. */
export function flagCommand(f: Flag, on: boolean | "reset", projectId?: string): string {
  return `kild flags ${on === "reset" ? "reset" : on ? "on" : "off"} ${f.key}${projectId ? ` --project ${projectId}` : ""}`;
}
