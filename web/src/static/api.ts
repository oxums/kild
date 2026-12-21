// Static sites REST seam (core/api/ops_static.go, D208). Same transport as
// envs and release: session cookie, Idempotency-Key on POST, problems as
// ApiError with the server's what / why / fix. Types are written by hand until
// the generated client has these operations. The blob PUT is a raw request
// (the file's bytes as the body) sent with XMLHttpRequest for upload progress.
// Live: a site's deployments are ordinary deployments, so the panel's
// deployments query (kept live by live/sync.ts) tells useStaticSite to re-read.
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { useDeployments } from "@/api/queries";
import type { Deployment, DeploymentState } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { enc, get, send } from "@/envs/api";
import { backendOf } from "@/traces/http";

export type Origin = "upload" | "build" | "";

/** One deployment of a site (StaticDeployView). */
export interface StaticDeploy {
  deploymentId: string;
  state: DeploymentState;
  title: string;
  message?: string;
  createdAt: string;
  by?: string;
  /** Its files are what the site serves now. */
  live: boolean;
  /** Its files are kept (static.deployments.keep). */
  kept: boolean;
  /** Kept, not live, and went live once. */
  canRollback: boolean;
  files: number;
  bytes: number;
  origin?: Origin;
  commit?: string;
  branch?: string;
  /** Its own address, always serving its files (before or after it is live), with the site's access rules and noindex (D308). */
  previewUrl?: string;
}

/** A _redirects rule (core/static/rules.Redirect). */
export interface Redirect {
  line: number;
  host?: string;
  from: string;
  query?: Record<string, string>;
  to: string;
  status: number;
  force?: boolean;
}

/** A _headers path block (core/static/rules.HeaderRule). */
export interface HeaderRule {
  line: number;
  path: string;
  host?: string;
  /** [name, value] in file order. */
  set?: [string, string][];
  /** Cloudflare "! Name": headers an earlier rule set that this one removes. */
  detach?: string[];
}

/** A bad line, a loop or a file left out (core/static/rules.Warning). */
export interface RuleWarning {
  file: string;
  line?: number;
  text: string;
}

export interface ServeStatus {
  running: boolean;
  addr: string;
  pid?: number;
  version?: string;
  /** Why it is not running, and how to fix it. */
  reason?: string;
  since: string;
}

export interface StaticConfig {
  buildCommand?: string;
  installCommand?: string;
  outputDirectory?: string;
  rootDirectory?: string;
  buildImage?: string;
  spa?: boolean;
  cleanUrls?: boolean;
  notFound?: string;
  proxy?: ProxyRule[];
}

export interface ProxyRule {
  path: string;
  service: string;
}

export interface StaticSite {
  id: string;
  name: string;
  environmentId: string;
  /** Its first domain. */
  url?: string;
  repo?: string;
  live?: StaticDeploy;
  /** Newest first: the kept ones, and any newer still on its way or failed. */
  deployments: StaticDeploy[];
  rules: { redirects: Redirect[]; headers: HeaderRule[]; warnings: RuleWarning[] };
  serve: ServeStatus;
  limits: { files: number; fileBytes: number; siteBytes: number };
  /** static.deployments.keep */
  keep: number;
  settings: StaticConfig;
  /** Why deployments have no preview address, and how to turn them on. */
  previewsOff?: string;
}

export interface StaticFile {
  path: string;
  size: number;
  type: string;
  hash: string;
  gzip?: boolean;
  brotli?: boolean;
  immutable?: boolean;
}

export interface StaticFiles {
  deploymentId: string;
  files: StaticFile[];
  bytes: number;
}

/** One file an upload offers. */
export interface Entry {
  path: string;
  hash: string;
  size: number;
}

export interface UploadView {
  /** The upload's id (upl_…). */
  deploy: string;
  /** Hashes still to send, once each. Empty: commit now. */
  missing: string[];
  missingBytes: number;
  files: number;
  bytes: number;
  expiresAt: string;
}

export interface CommitView {
  deployment: Deployment;
  warnings?: RuleWarning[];
  /** The deployment's preview address: it answers already, while the deployment waits or builds. */
  previewUrl?: string;
}

export interface Detected {
  framework?: string;
  buildCommand?: string;
  installCommand?: string;
  outputDirectory: string;
  notes?: string[];
}

export interface DetectInput {
  projectId: string;
  repo: string;
  branch?: string;
  rootDirectory?: string;
}

export interface PutOptions {
  /** Bytes of this file sent so far. */
  onProgress?(sent: number): void;
  signal?: AbortSignal;
}

export interface StaticApi {
  site(id: string): Promise<StaticSite>;
  /** A kept deployment's files; no deployment: the live one. */
  files(id: string, deployment?: string): Promise<StaticFiles>;
  start(id: string, files: Entry[], message?: string): Promise<UploadView>;
  /** Resume: what is still missing. */
  upload(id: string, deploy: string): Promise<UploadView>;
  put(hash: string, deploy: string, body: Blob, o?: PutOptions): Promise<void>;
  commit(id: string, deploy: string): Promise<CommitView>;
  rollback(id: string, deployment: string): Promise<Deployment>;
  detect(input: DetectInput): Promise<Detected>;
}

const base = (id: string) => `/v1/static/${enc(id)}`;

/** PUT of one file's bytes, with upload progress (fetch has none). */
function putBlob(path: string, body: Blob, o: PutOptions = {}): Promise<void> {
  return new Promise((resolve, reject) => {
    const x = new XMLHttpRequest();
    x.open("PUT", path);
    x.withCredentials = true;
    x.setRequestHeader("Accept", "application/json, application/problem+json");
    x.setRequestHeader("Content-Type", "application/octet-stream");
    x.upload.onprogress = (e) => o.onProgress?.(e.loaded);
    x.onerror = () => reject(new ApiError(0, "Can't reach the Kild server", "The file's upload was cut off. Check your connection; the upload retries and resumes on its own."));
    x.onabort = () => reject(new DOMException("Upload cancelled", "AbortError"));
    x.onload = () => {
      if (x.status >= 200 && x.status < 300) {
        o.onProgress?.(body.size);
        return resolve();
      }
      let data: unknown = x.responseText;
      try {
        data = x.responseText ? JSON.parse(x.responseText) : {};
      } catch {
        // keep the text
      }
      reject(toApiError(data, new Response(null, { status: x.status, statusText: x.statusText, headers: { "Retry-After": x.getResponseHeader("Retry-After") ?? "" } })));
    };
    o.signal?.addEventListener("abort", () => x.abort(), { once: true });
    if (o.signal?.aborted) return x.abort();
    x.send(body);
  });
}

const live: StaticApi = {
  site: (id) => get<StaticSite>(base(id)),
  files: (id, deployment) => get<StaticFiles>(`${base(id)}/files${deployment ? `?deployment=${enc(deployment)}` : ""}`),
  start: (id, files, message) => send<UploadView>("POST", `${base(id)}/deploys`, { files, ...(message ? { message } : {}) }),
  upload: (id, deploy) => get<UploadView>(`${base(id)}/deploys/${enc(deploy)}`),
  put: (hash, deploy, body, o) => putBlob(`/v1/static/blobs/${enc(hash)}?deploy=${enc(deploy)}`, body, o),
  commit: (id, deploy) => send<CommitView>("POST", `${base(id)}/deploys/${enc(deploy)}/commit`, {}),
  rollback: (id, deployment) => send<Deployment>("POST", `${base(id)}/rollback`, { deployment }),
  detect: (input) => send<Detected>("POST", "/v1/static/detect", input),
};

const backend = backendOf(live, () => import("@/mock/static").then((m) => m.mockStatic()));
/** Use this, never `live` or the mock directly. */
export const staticApi = backend.api;
export const setStaticOverride = backend.setOverride;

export const staticKey = {
  all: (id: string) => ["static", id] as const,
  site: (id: string) => ["static", id, "site"] as const,
  files: (id: string, deployment: string) => ["static", id, "files", deployment] as const,
  detect: (i: DetectInput) => ["static-detect", i.projectId, i.repo, i.branch ?? "", i.rootDirectory ?? ""] as const,
};

/**
 * The site, re-read whenever its deployments change: the panel's deployments
 * query is kept live by the env.<id> events (deployment.created / updated and
 * status), so a new deployment, a state change or a rollback shows here too.
 */
export function useStaticSite(id: string, enabled = true) {
  const q = useQuery({ queryKey: staticKey.site(id), queryFn: () => staticApi.site(id), enabled, staleTime: 5_000 });
  const deps = useDeployments(id, enabled).data;
  const sig = deps?.map((d) => `${d.id}:${d.state}`).join(",");
  const first = useRef(true);
  useEffect(() => {
    if (first.current) return void (first.current = false);
    // cancelRefetch false: one request even when several views hear the change.
    if (sig !== undefined) void queryClient.invalidateQueries({ queryKey: staticKey.all(id) }, { cancelRefetch: false });
  }, [sig, id]);
  return { ...q, deployments: deps };
}

export function useStaticFiles(id: string, deployment: string, enabled = true) {
  return useQuery({ queryKey: staticKey.files(id, deployment), queryFn: () => staticApi.files(id, deployment || undefined), enabled, staleTime: 60_000, placeholderData: (prev) => prev });
}
