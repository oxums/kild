// The Shell tab's REST seam and socket factory. Live: plain fetch with the
// session cookie, problems mapped by toApiError so screens show what/why/fix;
// WebSocket for the terminal. Mock (?mock=1): mock.ts, loaded on first use.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import { liveSocket, type SocketFactory } from "./protocol";

export interface Replica {
  index: number;
  handle: string;
  startedMs?: number;
  healthy: boolean;
}
export interface Replicas {
  replicas: Replica[];
  deploymentId: string;
  shell: boolean;
  files: boolean;
  portForward: boolean;
  shellReason?: string;
  filesReason?: string;
}
export interface ShellSessionInfo {
  id: string;
  resourceId: string;
  resourceName: string;
  environmentId: string;
  replica: number;
  shell: string;
  source: "web" | "cli" | string;
  startedMs: number;
}
export interface SshKey {
  type: string;
  fingerprint: string;
  comment: string;
  line: string;
}
export interface SshInfo {
  enabled: boolean;
  listening: boolean;
  port: number;
  host?: string;
  fingerprint: string;
  publicKey: string;
  error?: string;
  command?: string;
  user?: string;
  knownHosts: string;
  keys: SshKey[];
}

export interface ShellApi {
  replicas(resourceId: string): Promise<Replicas>;
  sessions(): Promise<ShellSessionInfo[]>;
  endSession(id: string): Promise<void>;
  ssh(resourceId?: string): Promise<SshInfo>;
  setSshKeys(keys: string): Promise<SshKey[]>;
  socket: SocketFactory;
}

async function call<T>(path: string, init: RequestInit & { json?: unknown } = {}): Promise<T> {
  const { json, ...rest } = init;
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json" };
  if (json !== undefined) headers["Content-Type"] = "application/json";
  let res: Response;
  try {
    res = await fetch(path, { credentials: "include", ...rest, headers, body: json !== undefined ? JSON.stringify(json) : undefined });
  } catch {
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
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

const live: ShellApi = {
  replicas: async (id) => {
    const r = await call<Replicas>(`/v1/resources/${enc(id)}/replicas`);
    return { ...r, replicas: r.replicas ?? [] };
  },
  sessions: async () => (await call<ShellSessionInfo[] | null>("/v1/me/shell-sessions")) ?? [],
  endSession: (id) => call(`/v1/me/shell-sessions/${enc(id)}`, { method: "DELETE" }),
  ssh: async (rid) => {
    const r = await call<SshInfo>(`/v1/ssh${rid ? `?resourceId=${enc(rid)}` : ""}`);
    return { ...r, keys: r.keys ?? [] };
  },
  setSshKeys: async (keys) => (await call<SshKey[] | null>("/v1/me/ssh-keys", { method: "PUT", json: { keys } })) ?? [],
  socket: liveSocket,
};

let mock: Promise<ShellApi> | null = null;
const impl = () => (bootMode() === "mock" ? (mock ??= import("./mock").then((m) => m.mockShellApi())) : Promise.resolve(live));

export const shellApi = {
  replicas: async (id: string) => (await impl()).replicas(id),
  sessions: async () => (await impl()).sessions(),
  endSession: async (id: string) => (await impl()).endSession(id),
  ssh: async (rid?: string) => (await impl()).ssh(rid),
  setSshKeys: async (keys: string) => (await impl()).setSshKeys(keys),
  socket: async () => (await impl()).socket,
};
