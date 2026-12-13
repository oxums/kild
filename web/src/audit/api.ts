// The audit REST seam (core/api/ops_audit.go). Same conventions as
// tokens/api.ts: cookie session, RFC 9457 problems → ApiError so the screen
// shows the server's what/why/fix. Mock (?mock=1): ./mock.ts, loaded on first
// use so the live bundle never carries it.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import { createClient, createConfig } from "@/gen/api/client";
import * as sdk from "@/gen/api/sdk.gen";
import type { AuditEntry, ListAuditData, VerifyResult, Workspace } from "@/gen/api/types.gen";
import { AUDIT_UI, apiParams, exportUrl, type AuditFilter, type ExportFormat } from "./logic";

export interface AuditPage {
  items: AuditEntry[];
  next?: string;
}

export interface Person {
  id: string;
  name: string;
  email: string;
}

export interface AuditApi {
  list(f: AuditFilter, after?: string): Promise<AuditPage>;
  verify(): Promise<VerifyResult>;
  /** Starts the download (a navigation in live mode, a generated file in the mock). */
  download(f: AuditFilter, format: ExportFormat): void;
  /** Admins only; rejects for others (the actor filter then offers who appears in the log). */
  users(): Promise<Person[]>;
  workspaces(): Promise<Workspace[]>;
}

async function get<T>(path: string): Promise<T> {
  let res: Response;
  try {
    res = await fetch(path, { credentials: "include", headers: { Accept: "application/json, application/problem+json" } });
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") throw err;
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
  if (res.ok) return (await res.json()) as T;
  const text = await res.text();
  let problem: unknown = text;
  try {
    problem = JSON.parse(text);
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  throw toApiError(problem, res);
}

const client = createClient(createConfig({ baseUrl: "", credentials: "include", throwOnError: true }));
client.interceptors.request.use((req) => {
  req.headers.set("Accept", "application/json, application/problem+json");
  return req;
});
client.interceptors.error.use((err, res) => toApiError(err, res));

const live: AuditApi = {
  list: async (f, after) => {
    const query = { ...Object.fromEntries(apiParams(f)), limit: AUDIT_UI.pageSize, after } as ListAuditData["query"];
    const { data } = await sdk.listAudit({ client, throwOnError: true, query });
    return { items: data.items ?? [], next: data.next || undefined };
  },
  verify: () => get("/v1/audit/verify"),
  download: (f, format) => {
    // A plain link: the browser streams the file with the session cookie, no blob in memory.
    const a = Object.assign(document.createElement("a"), { href: exportUrl(f, format), download: "" });
    a.click();
  },
  users: async () => {
    const r = await get<{ items: { id: string; name: string; email: string }[] | null }>("/v1/users");
    return (r.items ?? []).map(({ id, name, email }) => ({ id, name, email }));
  },
  workspaces: async () => (await get<{ items: Workspace[] | null }>("/v1/workspaces")).items ?? [],
};

let mock: Promise<AuditApi> | null = null;
let override: AuditApi | null = null;
const backend = (): Promise<AuditApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("./mock").then((m) => m.mockAudit())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setAuditApi(a: AuditApi | null) {
  override = a;
  mock = null;
}

export const auditApi: { [K in keyof AuditApi]: (...a: Parameters<AuditApi[K]>) => Promise<Awaited<ReturnType<AuditApi[K]>>> } = {
  list: (f, after) => backend().then((b) => b.list(f, after)),
  verify: () => backend().then((b) => b.verify()),
  download: (f, format) => backend().then((b) => b.download(f, format)),
  users: () => backend().then((b) => b.users()),
  workspaces: () => backend().then((b) => b.workspaces()),
};
