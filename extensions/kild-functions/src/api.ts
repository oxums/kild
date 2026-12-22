// The Kild API this extension uses (documented at /v1/docs, tag Functions).
// The editor page is served by Kild itself, so requests are same-origin and
// carry the dashboard's session cookie; nothing here stores a credential.

import { CUT_OFF, failedResult, readCompile, type CompileEvent, type CompileResult } from "./compile";

export interface FnFile {
  path: string;
  content: string;
  /** base64: a binary file, content is its bytes in standard base64. Empty or utf8: text. */
  encoding?: "utf8" | "base64" | "";
}
export interface Spec {
  entry?: string;
  files?: FnFile[];
  [k: string]: unknown;
}
export interface DeploymentView {
  id: string;
  state: string;
  revision: number;
}
export interface FunctionView {
  id: string;
  environmentId: string;
  projectId: string;
  name: string;
  revision: number;
  runner?: string;
  runnerError?: string;
  spec: Spec;
  serving?: DeploymentView;
  latest?: DeploymentView;
}
export interface Workcopy {
  functionId: string;
  environmentId: string;
  spec: Spec;
  baseRevision: number;
  head: number;
  version: number;
  dirty: boolean;
  stale: boolean;
  client?: string;
  /** The editor tab that saved it last (its random session id). */
  session?: string;
  updatedAt?: string;
}
export interface Check {
  errors: string[] | null;
  warnings: string[] | null;
  tier?: string;
}
export interface Invocation {
  id: string;
  functionId: string;
  trigger: string;
  method?: string;
  path?: string;
  status: number;
  durationMs: number;
  error?: string;
  logs?: string[] | null;
  detail?: string;
  at: string;
}
export interface TestBody {
  trigger?: "http" | "schedule" | "queue";
  method?: string;
  path?: string;
  query?: string;
  headers?: Record<string, string>;
  body?: string;
  messages?: unknown[];
  cron?: string;
}
export interface TestResult {
  invocation: Invocation;
  status: number;
  headers: Record<string, string>;
  body: string;
  base64: boolean;
}
export interface LogLine {
  seq?: number | string;
  timeMs?: number | string;
  level?: string;
  /** build, stdout, stderr or system. */
  stream?: string;
  text?: string;
}
/** A process-tier function's development copy: a temporary build of your working copy. */
export interface DevCopy {
  state: "none" | "waiting" | "building" | "starting" | "ready" | "failed" | "cancelled";
  deploymentId?: string;
  version?: string;
  message?: string;
  process: boolean;
  current?: boolean;
  startedAt?: string;
}
export interface ConversationItem {
  role: "user" | "assistant";
  text: string;
  /** The model id that served an answer, as the provider reported it. */
  model?: string;
}
/** The provider, model and effort coding tasks use here (ai.coding.*), or why none resolves. */
export interface AISelection {
  provider?: string;
  model?: string;
  effort?: string;
  problem?: string;
}
export interface AgentResult {
  conversation: { id: string; title: string; items?: ConversationItem[] | null };
  before: Workcopy;
  after: Workcopy;
  changed: string[] | null;
}
export interface WorkcopyPut {
  spec?: Spec;
  files?: FnFile[];
  delete?: string[];
  rename?: Record<string, string>;
  entry?: string;
  baseVersion?: number;
  client: "vscode";
  /** This tab's random id: its own saves never conflict with each other, and it skips its own events. */
  session: string;
}

/** An API error: the problem document's title, detail and code. */
export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly title: string,
    readonly detail: string,
  ) {
    super(detail ? `${title}: ${detail}` : title);
  }
}

export class Api {
  constructor(
    readonly server: string,
    readonly fnId: string,
  ) {}

  private async req<T>(method: string, path: string, body?: unknown): Promise<T> {
    let res: Response;
    try {
      res = await fetch(this.server + path, {
        method,
        credentials: "include",
        headers: body === undefined ? {} : { "Content-Type": "application/json" },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
    } catch (e) {
      throw new ApiError(0, "offline", "Kild is not reachable", `${String(e)}. Check that the server is running and this tab is still online, then try again.`);
    }
    if (res.status === 204) return undefined as T;
    const text = await res.text();
    let json: unknown;
    try {
      json = text ? JSON.parse(text) : undefined;
    } catch {
      json = undefined;
    }
    if (!res.ok) throw this.problem(res.status, json, text);
    return json as T;
  }

  private problem(status: number, json: unknown, text: string): ApiError {
    const p = (json ?? {}) as { title?: string; detail?: string; code?: string };
    if (status === 401) return new ApiError(401, "unauthenticated", "Your Kild session ended", "Sign in again in the Kild dashboard, then reload this tab.");
    return new ApiError(status, p.code ?? "error", p.title ?? `Kild answered ${status}`, p.detail ?? text.slice(0, 300));
  }

  /** Compiles files as they are in the editor; what happens comes to `on`. Aborting stops it, and throws. */
  async compile(body: { language: unknown; entry?: string; files: FnFile[] }, on: (e: CompileEvent) => void, signal: AbortSignal): Promise<CompileResult> {
    let res: Response;
    try {
      res = await fetch(`${this.server}${this.base}/compile`, {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json", Accept: "application/x-ndjson, application/problem+json" },
        body: JSON.stringify(body),
        signal,
      });
    } catch (e) {
      if (signal.aborted) throw e;
      throw new ApiError(0, "offline", "Kild is not reachable", `${String(e)}. Check that the server is running and this tab is still online, then compile again.`);
    }
    if (!res.ok) {
      const text = await res.text();
      let json: unknown;
      try {
        json = JSON.parse(text);
      } catch {
        json = undefined;
      }
      throw this.problem(res.status, json, text);
    }
    return res.body ? readCompile(res.body, on) : failedResult(CUT_OFF);
  }

  private get base() {
    return `/v1/functions/${encodeURIComponent(this.fnId)}`;
  }

  fn = () => this.req<FunctionView>("GET", this.base);
  workcopy = () => this.req<Workcopy>("GET", `${this.base}/workcopy`);
  save = (body: WorkcopyPut) => this.req<Workcopy>("PUT", `${this.base}/workcopy`, body);
  discard = () => this.req<Workcopy>("DELETE", `${this.base}/workcopy`);
  check = (spec: Spec) => this.req<Check>("POST", `${this.base}/check`, { spec });
  deploy = (spec: Spec, baseRevision: number, message: string) =>
    this.req<{ revision: number; warnings: string[] | null; deployment?: DeploymentView }>("PUT", this.base, { spec, baseRevision, message, deploy: true });
  testDev = (body: TestBody) => this.req<TestResult>("POST", `${this.base}/workcopy/test`, body);
  testDeployed = (body: TestBody) => this.req<TestResult>("POST", `${this.base}/test`, body);
  invocations = (limit: number) => this.req<{ items: Invocation[] | null }>("GET", `${this.base}/invocations?limit=${limit}`);
  devStart = () => this.req<DevCopy>("POST", `${this.base}/workcopy/dev`);
  devStatus = () => this.req<DevCopy>("GET", `${this.base}/workcopy/dev`);
  devStop = () => this.req<unknown>("DELETE", `${this.base}/workcopy/dev`);
  devLogs = (after: number) => this.req<{ lines: LogLine[] | null; nextSeq: number | string }>("GET", `${this.base}/workcopy/logs?after=${after}`);
  ask = (text: string, conversationId?: string, file?: string) => this.req<AgentResult>("POST", `${this.base}/workcopy/agent`, { text, conversationId, file });
  /** Which provider and model the agent asks: it uses the coding tasks' choice (ai.coding.*). */
  aiChoice = (envId: string) =>
    this.req<{ coding: AISelection; items: { id: string; name: string; displayName: string }[] | null }>("GET", `/v1/ai/providers?environmentId=${encodeURIComponent(envId)}`);
  settingsURL = (q: string) => `${this.server}/settings?q=${encodeURIComponent(q)}`;
  liveURL = (envId: string) => `${this.server}/v1/live/stream?topic=${encodeURIComponent(`env.${envId}`)}`;
  dashboardURL = (fn: FunctionView) => `${this.server}/p/${encodeURIComponent(fn.projectId)}/e/${encodeURIComponent(fn.environmentId)}?sel=${encodeURIComponent(fn.id)}&tab=code`;
}
