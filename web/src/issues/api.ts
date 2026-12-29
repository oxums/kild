// The errors REST seam (core/api/ops_issues.go, D375): stack traces found in
// the logs, grouped. Reading needs what reading logs needs; changing, Edit on
// the environment. Live: issues.changed on project.<id>.issues names which ones
// changed. ?mock=1 uses ./mock.ts, loaded on first use.
import { backendOf, o } from "@/traces/http";
import { postTest } from "./sdk";
import type { DeploymentIssues, IssueChange, IssueDetail, IssueEventPage, IssueKeyChange, IssueKeyView, IssueKind, IssuePage, IssueStatus, IssueView, SourceMap, SourceMapsView } from "./types";

export interface IssueQuery {
  status?: IssueStatus | "all";
  environment?: string;
  service?: string;
  deployment?: string;
  kind?: IssueKind;
  q?: string;
  sort?: "last" | "count";
  after?: string;
}

export interface IssuesApi {
  list(projectId: string, query: IssueQuery): Promise<IssuePage>;
  get(projectId: string, id: string): Promise<IssueDetail>;
  events(projectId: string, id: string, after?: string): Promise<IssueEventPage>;
  /** All or none of them. */
  change(projectId: string, ids: string[], change: IssueChange): Promise<IssueView[]>;
  /** The person confirmed it. */
  remove(projectId: string, ids: string[]): Promise<void>;
  /** from become part of id. Cannot be undone. */
  merge(projectId: string, id: string, from: string[]): Promise<IssueView>;
  split(projectId: string, id: string): Promise<IssueView>;
  ofDeployment(deploymentId: string): Promise<DeploymentIssues>;

  // Errors from Sentry's SDKs (core/api/ops_issues_sdk.go, D384).
  key(serviceId: string): Promise<IssueKeyView>;
  setKey(serviceId: string, change: IssueKeyChange): Promise<IssueKeyView>;
  sourceMaps(deploymentId: string): Promise<SourceMapsView>;
  /** path: of the built script, as a browser asks for it. */
  uploadSourceMap(deploymentId: string, path: string, map: Blob): Promise<SourceMap>;
  /** Sends one error to the address of the DSN, as a page with the SDK would. wait: for an answer, in ms. */
  sendTest(dsn: string, wait: number): Promise<void>;
}

// The generated client without its generated functions, which do not exist yet.
const security = [{ scheme: "bearer", type: "http" } as const, { in: "cookie", name: "kild_session", type: "apiKey" } as const];
const json = { "Content-Type": "application/json" };
const call = async <T>(method: "get" | "post" | "patch" | "delete", url: string, rest: { path: Record<string, string>; query?: object; body?: unknown }) =>
  (await o.client[method]({ throwOnError: true, security, url, ...rest, query: rest.query as Record<string, unknown>, headers: rest.body ? json : undefined })).data as T;

const all = "/v1/projects/{id}/issues";
const one = `${all}/{issue}`;
const live: IssuesApi = {
  list: (id, query) => call("get", all, { path: { id }, query }),
  get: (id, issue) => call("get", one, { path: { id, issue } }),
  events: (id, issue, after) => call("get", `${one}/events`, { path: { id, issue }, query: { after } }),
  change: (id, ids, change) =>
    ids.length === 1 ? call<IssueView>("patch", one, { path: { id, issue: ids[0]! }, body: change }).then((v) => [v]) : call("post", `${all}/bulk`, { path: { id }, body: { ids, change } }),
  remove: (id, ids) => call("post", `${all}/bulk`, { path: { id }, body: { ids, delete: true, confirm: true } }),
  merge: (id, issue, from) => call("post", `${one}/merge`, { path: { id, issue }, body: { from } }),
  split: (id, issue) => call("post", `${one}/split`, { path: { id, issue } }),
  ofDeployment: (id) => call("get", "/v1/deployments/{id}/issues", { path: { id } }),
  key: (id) => call("get", "/v1/services/{id}/errors-key", { path: { id } }),
  setKey: (id, body) => call("post", "/v1/services/{id}/errors-key", { path: { id }, body }),
  sourceMaps: (id) => call("get", "/v1/deployments/{id}/sourcemaps", { path: { id } }),
  // The file as it is: nothing here needs to read it.
  uploadSourceMap: async (id, path, map) =>
    (await o.client.post({ throwOnError: true, security, url: "/v1/deployments/{id}/sourcemaps", path: { id }, query: { path }, body: map, bodySerializer: null, headers: json })).data as SourceMap,
  sendTest: postTest,
};

const b = backendOf<IssuesApi>(live, () => import("./mock").then((m) => m.mockIssues()));
/** Use this, never `live` or the mock directly. */
export const issuesApi = b.api;
/** Tests: replace the backend. */
export const setIssuesApi = b.setOverride;
