// The environment REST seam: duplicate, sync, protection and change requests
// (core/api/ops_envs_copy.go, ops_envs_protection.go, ops_projects.go). Plain
// fetch with the session cookie, an Idempotency-Key on every POST, problems
// mapped to ApiError so dialogs show the server's what/why/fix. The in-browser
// mock (?mock=1) has no copy engine: calls there explain that instead.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import type { Environment } from "@/api/types";
import { bootMode } from "@/app/boot";

export type NoteKind = "sealed_variable" | "secret_variable" | "reference_dropped" | "custom_domain" | "tcp_proxy" | "domain_renamed" | "starts_empty" | "branch_kept" | "database_branched" | "branch_failed";

/** What a copy or sync did not carry over as-is, and what to do about it. */
export interface CopyNote {
  resourceId?: string;
  resource?: string;
  kind: NoteKind;
  key?: string;
  detail: string;
}

export interface FieldChange {
  path: string;
  before: unknown;
  after: unknown;
}

export interface ResourceDiff {
  id: string;
  name: string;
  kind: string;
  change: "added" | "removed" | "changed";
  fields?: FieldChange[];
}

export interface DocumentDiff {
  resources: ResourceDiff[];
  fields?: FieldChange[];
}

export type DuplicateMode = "staged" | "apply" | "deploy";

export interface DuplicateResult {
  environment: Environment;
  revision?: number;
  deployments: unknown[];
  notes: CopyNote[];
}

export interface SyncPreview {
  from: Environment;
  to: Environment;
  diff: DocumentDiff;
  notes: CopyNote[];
  removes: string[];
}

export interface Protection {
  roles?: string[];
  users?: string[];
  requireApproval?: boolean;
}

export interface EnvironmentFull extends Environment {
  protection?: Protection;
}

export interface Person {
  id: string;
  name: string;
  initials: string;
  color: string;
  avatarUrl?: string;
}

export type RequestState = "open" | "approved" | "rejected" | "withdrawn" | "expired";

export interface ChangeRequest {
  id: string;
  environmentId: string;
  projectId: string;
  changesetId: string;
  authorId: string;
  state: RequestState;
  message?: string;
  changes: number;
  deploy: boolean;
  decidedBy?: string;
  decidedAt?: string;
  reason?: string;
  revision?: number;
  createdAt: string;
  updatedAt: string;
  author?: Person;
  decider?: Person;
  canDecide: boolean;
  /** Approval was switched off while it waited: whoever may change the environment applies it (canDecide), or its author withdraws it. */
  approvalOff?: boolean;
  diff?: DocumentDiff;
  /** What was looked at (single reads of an open request), sent along with the approval. */
  version?: string;
  // Deploy gates (src/gates, core/gates): a deploy approval instead of a draft to apply.
  kind?: "" | "deploy";
  deploymentIds?: string[];
  resourceIds?: string[];
  trigger?: string;
  commitSha?: string;
  repository?: string;
  /** Single reads: the names of the services a deploy approval lets start. */
  services?: string[];
  /** Approvals needed; 0 or 1: one. */
  required?: number;
  approvals?: { userId: string; at: string; via?: string; login?: string }[];
  approvers?: Person[];
  expiresAt?: string;
}

// ---- transport (shared with src/previews) ----

export async function call(path: string, init: RequestInit & { json?: unknown } = {}): Promise<Response> {
  if (bootMode() === "mock")
    throw new ApiError(501, "Not in the demo backend", "Environment copies, syncs, approvals and PR environments need a real Kild server. Run `kild server` and open its address instead of ?mock=1.", "not_in_mock");
  const { json, ...rest } = init;
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json" };
  if (json !== undefined) headers["Content-Type"] = "application/json";
  if (rest.method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  let res: Response;
  try {
    res = await fetch(path, { credentials: "include", ...rest, headers, body: json !== undefined ? JSON.stringify(json) : undefined });
  } catch {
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

export const get = async <T>(path: string) => (await (await call(path)).json()) as T;
export const send = async <T>(method: string, path: string, json?: unknown) => {
  const res = await call(path, { method, json });
  return (res.status === 204 || res.status === 202 ? undefined : await res.json()) as T;
};
export const enc = encodeURIComponent;

// ---- query keys (here, so live.ts stays out of the dialogs' bundles) ----

export const requestsKey = (envId: string) => ["change-requests", envId] as const;
export const envFullKey = (envId: string) => ["env-full", envId] as const;
export const previewsKey = (projectId: string) => ["previews", projectId] as const;

// ---- calls ----

export const envsApi = {
  environment: (id: string) => get<EnvironmentFull>(`/v1/environments/${enc(id)}`),
  create: (projectId: string, name: string) => send<Environment>("POST", `/v1/projects/${enc(projectId)}/environments`, { name }),
  update: (id: string, patch: { name?: string; protected?: boolean; protection?: Protection }) => send<EnvironmentFull>("PATCH", `/v1/environments/${enc(id)}`, patch),
  remove: (id: string, confirm: string) => send<void>("DELETE", `/v1/environments/${enc(id)}?confirm=${enc(confirm)}`),

  duplicate: (id: string, name: string, mode: DuplicateMode) => send<DuplicateResult>("POST", `/v1/environments/${enc(id)}/duplicate`, { name, mode }),
  syncPreview: (id: string, from: string) => get<SyncPreview>(`/v1/environments/${enc(id)}/sync?from=${enc(from)}`),
  /** Stages the picked differences into your draft of `id`. `resources` empty = all; `confirm` = the target's name when asked. */
  sync: (id: string, input: { from: string; resources: string[]; shared: boolean; confirm?: string }) => send<unknown>("POST", `/v1/environments/${enc(id)}/sync`, input),

  requests: async (envId: string, state?: RequestState) => (await get<ChangeRequest[] | null>(`/v1/environments/${enc(envId)}/change-requests${state ? `?state=${state}` : ""}`)) ?? [],
  request: (id: string) => get<ChangeRequest>(`/v1/change-requests/${enc(id)}`),
  ask: (envId: string, message: string, deploy: boolean) => send<ChangeRequest>("POST", `/v1/environments/${enc(envId)}/change-requests`, { message, deploy }),
  approve: async (id: string, version?: string, confirmDestructive = false) => (await send<{ request: ChangeRequest }>("POST", `/v1/change-requests/${enc(id)}/approve`, { version, confirmDestructive })).request,
  reject: (id: string, reason: string) => send<ChangeRequest>("POST", `/v1/change-requests/${enc(id)}/reject`, { reason }),
  withdraw: (id: string) => send<void>("DELETE", `/v1/change-requests/${enc(id)}`),
};
