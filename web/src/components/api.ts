// Drop-in component packages (core/api/ops_packages.go, D99): the .kpkg files in
// the server's drop-in folder, each verified (SHA256SUMS, minisign signature),
// negotiated and loaded, or refused with what to fix. Also the support tiers.
// Mock (?mock=1): ./mock.ts, loaded on first use.
// shortcut: hand-written fetch while gen/openapi lags the server; swap for sdk.gen calls after `just gen`.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";

export type Tier = "official" | "verified" | "community" | "experimental";
export type PackageState = "loaded" | "rejected" | "missing";

/** Where a component comes from: its package file and who signed it. */
export interface PackageRef {
  file: string;
  sha256: string;
  /** "official", "trusted", "index" (the key its index lists), or empty for unsigned. */
  signer?: string;
  /** The component index it was installed from (D362); absent: added by hand. */
  index?: string;
  keyId?: string;
  publisher?: string;
  version: string;
}

/** What a component in WebAssembly is held to (D367). */
export interface ComponentSandbox {
  internet: boolean;
  /** The only hosts it reaches; empty with internet: every public one. */
  hosts: string[];
  /** Absent for one that is not installed. */
  memoryBytes?: number;
  callTimeoutMs?: number;
}

export interface ComponentPackage extends PackageRef {
  state: PackageState;
  /** Why it was refused and how to fix it. */
  error?: string;
  id?: string;
  kind?: string;
  stability?: string;
  description?: string;
  /** wasm: WebAssembly, in a sandbox, with one file for every platform. */
  mode?: "process" | "native" | "wasm";
  /** Mode wasm: what holds it. */
  sandbox?: ComponentSandbox;
  platform: string;
  platforms?: string[] | null;
  contracts?: Record<string, string> | null;
  tier?: Tier;
  size: number;
  instances: number;
  checkedAt: string;
}

export interface TierInfo {
  tier: Tier;
  title: string;
  promise: string;
}

export interface PackageList {
  items: ComponentPackage[] | null;
  dir: string;
  platform: string;
  allowUnsigned: boolean;
  trustedKeys: number;
  tiers: TierInfo[] | null;
}

export interface PackagesApi {
  list(): Promise<PackageList>;
  rescan(): Promise<PackageList>;
  /** Stores the file as `name` (default: its own name); replace overwrites a file of that name. */
  upload(file: File, replace?: boolean, name?: string): Promise<ComponentPackage>;
  remove(file: string): Promise<void>;
}

// ---- live ----

/** JSON request with Kild's problem → ApiError mapping. Shared with the flags seam. */
export async function call<T>(method: string, path: string, body?: unknown, raw?: Blob): Promise<T> {
  let res: Response;
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (raw) headers["Content-Type"] = "application/octet-stream";
  if (method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  try {
    res = await fetch(path, { method, credentials: "include", headers, body: raw ?? (body === undefined ? undefined : JSON.stringify(body)) });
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

const live: PackagesApi = {
  list: () => call("GET", "/v1/component-packages"),
  rescan: () => call("POST", "/v1/component-packages/rescan"),
  upload: (f, replace, name = f.name) => call("PUT", `/v1/component-packages/${enc(name)}${replace ? "?replace=true" : ""}`, undefined, f),
  remove: (file) => call("DELETE", `/v1/component-packages/${enc(file)}?confirm=true`),
};

// ---- pick the backend ----

let override: PackagesApi | null = null;
let mock: Promise<PackagesApi> | null = null;
const backend = (): Promise<PackagesApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("./mock").then((m) => m.mockPackages())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setPackagesApi(a: PackagesApi | null) {
  override = a;
}

export const packagesApi = new Proxy({} as PackagesApi, {
  get: (_, k: keyof PackagesApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as PackagesApi;

export const packagesKey = ["component-packages"] as const;
