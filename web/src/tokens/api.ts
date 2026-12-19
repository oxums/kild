// The token and federation REST seam (core/api/ops_auth.go tokens,
// core/api/ops_tokens.go). Same conventions as api/http.ts and the other P2
// screens: cookie session, an Idempotency-Key on every POST, RFC 9457
// problems → ApiError, so screens show the server's what/why/fix.
// Mock (?mock=1): src/mock/tokens.ts, loaded on first use so the live bundle
// never carries it.
// shortcut: hand-written fetch calls until `bun run gen:api` has the trust operations; then swap for sdk calls
// (operation ids list-tokens, create-token, rotate-token, revoke-token, token-options, *-token-trust(s), test-token-trust).
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import type { ApproveDeviceInput, CreateTokenInput, DeviceRequest, NewToken, RotatedToken, Token, TokenOptions, Trust, TrustInput, TrustTestInput, TrustTestResult } from "./types";

export interface TokensApi {
  list(): Promise<Token[]>;
  create(input: CreateTokenInput): Promise<NewToken>;
  /** graceSeconds undefined: the server default; 0: the old secret stops at once. */
  rotate(id: string, graceSeconds?: number): Promise<RotatedToken>;
  revoke(id: string): Promise<void>;
  /** PATCH /v1/me/tokens/{id} {name}: 1 to 200 characters. */
  rename(id: string, name: string): Promise<Token>;
  options(): Promise<TokenOptions>;

  /** The approval page of `kild link` (signed-in session only). The code as typed: any case, dash optional. */
  deviceRequest(userCode: string): Promise<DeviceRequest>;
  approveDevice(userCode: string, input: ApproveDeviceInput): Promise<DeviceRequest>;
  denyDevice(userCode: string): Promise<DeviceRequest>;

  trusts(projectId: string): Promise<Trust[]>;
  trust(projectId: string, id: string): Promise<Trust>;
  createTrust(projectId: string, input: TrustInput): Promise<Trust>;
  updateTrust(projectId: string, id: string, input: TrustInput): Promise<Trust>;
  /** `confirm` must be the rule's name. */
  deleteTrust(projectId: string, id: string, confirm: string): Promise<void>;
  testTrust(projectId: string, input: TrustTestInput): Promise<TrustTestResult>;
}

// ---- live ----

async function call(path: string, init: RequestInit & { json?: unknown } = {}): Promise<Response> {
  const { json, ...rest } = init;
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json" };
  if (json !== undefined) headers["Content-Type"] = "application/json";
  if (rest.method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  let res: Response;
  try {
    res = await fetch(path, { credentials: "include", ...rest, headers, body: json !== undefined ? JSON.stringify(json) : undefined });
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") throw err;
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
  if (res.ok) return res;
  const text = await res.text();
  let problem: unknown = text;
  try {
    problem = JSON.parse(text);
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  throw toApiError(problem, res);
}

const get = async <T>(path: string) => (await (await call(path)).json()) as T;
const send = async <T>(method: string, path: string, json?: unknown) => {
  const res = await call(path, { method, json });
  return (res.status === 204 ? undefined : await res.json()) as T;
};
const enc = encodeURIComponent;
const trusts = (pid: string) => `/v1/projects/${enc(pid)}/token-trusts`;

/** Lists come as a bare array or `{items}`; null means none. */
function list<T>(v: unknown): T[] {
  if (Array.isArray(v)) return v as T[];
  const items = (v as { items?: unknown[] } | null)?.items;
  return Array.isArray(items) ? (items as T[]) : [];
}

const live: TokensApi = {
  list: async () => list<Token>(await get("/v1/me/tokens")),
  create: (input) => send("POST", "/v1/me/tokens", input),
  rotate: (id, graceSeconds) => send("POST", `/v1/me/tokens/${enc(id)}/rotate`, graceSeconds === undefined ? {} : { graceSeconds }),
  revoke: (id) => send("DELETE", `/v1/me/tokens/${enc(id)}`),
  rename: (id, name) => send("PATCH", `/v1/me/tokens/${enc(id)}`, { name }),
  options: () => get("/v1/token-options"),

  deviceRequest: (code) => get(`/v1/auth/device/${enc(code)}`),
  approveDevice: (code, input) => send("POST", `/v1/auth/device/${enc(code)}/approve`, input),
  denyDevice: (code) => send("POST", `/v1/auth/device/${enc(code)}/deny`),

  trusts: async (pid) => list<Trust>(await get(trusts(pid))),
  trust: (pid, id) => get(`${trusts(pid)}/${enc(id)}`),
  createTrust: (pid, input) => send("POST", trusts(pid), input),
  updateTrust: (pid, id, input) => send("PUT", `${trusts(pid)}/${enc(id)}`, input),
  deleteTrust: (pid, id, confirm) => send("DELETE", `${trusts(pid)}/${enc(id)}?confirm=${enc(confirm)}`),
  testTrust: (pid, input) => send("POST", `${trusts(pid)}/test`, input),
};

// ---- pick the backend ----

let mock: Promise<TokensApi> | null = null;
let override: TokensApi | null = null;
const backend = (): Promise<TokensApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/tokens").then((m) => m.mockTokens())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setTokensApi(a: TokensApi | null) {
  override = a;
  mock = null;
}

/** The token API: every method waits for the backend (live or mock) and calls it. */
export const tokensApi = new Proxy({} as TokensApi, {
  get: (_, k: keyof TokensApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as TokensApi;
