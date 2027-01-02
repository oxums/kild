// The GitHub source REST seam (core/api/ops_sources*.go). Live: fetch with the
// session cookie, an Idempotency-Key on every POST, RFC 9457 problems → the
// app's ApiError. Mock (?mock=1): src/mock/sources.ts, loaded on first use so
// the live bundle never carries it.
// shortcut: hand-written fetch calls until `bun run gen:api` has the sources operations; then swap for sdk calls.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import * as sdk from "@/gen/api/sdk.gen";
import type { SourceBranches, SourceRepos } from "@/gen/api/types.gen";
import { o } from "@/traces/http";
import type { Addresses, GitHubHookView, GitHubManifest, GitHubRepoList, GitHubSources, GitHubURLs, SourceAccess } from "./types";

export interface SourcesApi {
  /** refresh: re-read the apps and installations from GitHub instead of the server's cache. */
  github(refresh?: boolean): Promise<GitHubSources>;
  /** Every repository across the app's installations; refresh skips the server's cache. */
  repos(q: { projectId?: string; refresh?: boolean }): Promise<GitHubRepoList>;
  /** Every repository of every connected source: GitHub, GitLab, Gitea, git (D469). */
  all(projectId: string): Promise<SourceRepos>;
  /** Some branches of a repository; q finds the others. */
  branches(q: { projectId: string; instanceId: string; repository: string; q?: string }): Promise<SourceBranches>;
  /** Admins: the form to post to GitHub to create the app (under `org` if given; `isPublic`: every account can install it), with the chosen addresses. */
  manifest(org?: string, addrs?: Addresses, isPublic?: boolean): Promise<GitHubManifest>;
  /** Admins: the URLs a new app would get for these addresses, and the addresses to choose from. */
  urls(addrs?: Addresses): Promise<GitHubURLs>;
  /** Admins: an existing app's URLs on GitHub against the configured (or given) addresses. */
  appUrls(instanceId: string, addrs?: Addresses): Promise<GitHubHookView>;
  /** Admins: points the app's webhook at the webhook address through GitHub's API; returns the comparison afterwards. */
  updateAppUrls(instanceId: string, addrs?: Addresses): Promise<GitHubHookView>;
  /** Where to send the browser to connect this user's GitHub account (single sign-on's link flow, `connectUrl`); it comes back to `returnTo`. */
  connect(input: { connectUrl: string; returnTo: string }): Promise<{ url: string }>;
  /** Unlinks the account (DELETE /v1/me/identities/{providerId}). */
  disconnect(providerId: string): Promise<void>;
  /** Removes the app from Kild (DELETE /v1/components/{id}?confirm=<instance name>); it stays on GitHub. */
  deleteApp(instanceId: string, confirmName: string): Promise<void>;
  /** Approve-from-GitHub's permission per source (GET /v1/sources/access); refresh asks GitHub now (Check again). */
  access(refresh?: boolean): Promise<SourceAccess[]>;
}

async function call<T>(path: string, init: RequestInit & { json?: unknown } = {}): Promise<T> {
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
  if (res.status === 204) return undefined as T;
  const text = await res.text();
  let body: unknown = text;
  try {
    body = JSON.parse(text);
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  if (!res.ok) throw toApiError(body, res);
  return body as T;
}

const qs = (o: Record<string, string | boolean | undefined>) => {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(o)) if (v !== undefined && v !== "" && v !== false) p.set(k, String(v));
  return p.size ? `?${p}` : "";
};

const live: SourcesApi = {
  github: async (refresh) => {
    const s = await call<GitHubSources>(`/v1/sources/github${qs({ refresh })}`);
    return { ...s, apps: (s.apps ?? []).map((a) => ({ ...a, installations: a.installations ?? [] })), account: s.account ?? null };
  },
  repos: async (q) => {
    const r = await call<GitHubRepoList>(`/v1/sources/github/repositories${qs({ projectId: q.projectId, refresh: q.refresh })}`);
    return { items: r.items ?? [], problems: r.problems ?? [] };
  },
  all: async (projectId) => (await sdk.listSourceRepositories({ ...o, query: { projectId } })).data,
  branches: async ({ instanceId, ...query }) => (await sdk.listSourceBranches({ ...o, path: { instance: instanceId }, query })).data,
  manifest: (org, a, isPublic) => call(`/v1/sources/github/manifest${qs({ org, public: isPublic ? "true" : undefined, callbackUrl: a?.callbackUrl, webhookUrl: a?.webhookUrl })}`),
  urls: (a) => call(`/v1/sources/github/urls${qs({ callbackUrl: a?.callbackUrl, webhookUrl: a?.webhookUrl })}`),
  appUrls: (id, a) => call(`/v1/sources/github/${encodeURIComponent(id)}/urls${qs({ callbackUrl: a?.callbackUrl, webhookUrl: a?.webhookUrl })}`),
  updateAppUrls: (id, a) => call(`/v1/sources/github/${encodeURIComponent(id)}/urls`, { method: "POST", json: { callbackUrl: a?.callbackUrl || undefined, webhookUrl: a?.webhookUrl || undefined } }),
  connect: async ({ connectUrl, returnTo }) => {
    const u = new URL(connectUrl, location.origin);
    u.searchParams.set("redirect", returnTo);
    return { url: u.pathname + u.search };
  },
  disconnect: (providerId) => call(`/v1/me/identities/${encodeURIComponent(providerId)}`, { method: "DELETE" }),
  deleteApp: (id, name) => call(`/v1/components/${encodeURIComponent(id)}${qs({ confirm: name })}`, { method: "DELETE" }),
  access: async (refresh) => (await call<SourceAccess[] | null>(`/v1/sources/access${qs({ refresh })}`)) ?? [],
};

let mock: Promise<SourcesApi> | null = null;
const impl = () => (bootMode() === "mock" ? (mock ??= import("@/mock/sources").then((m) => m.mockSources())) : Promise.resolve(live));

/** The sources API: every method waits for the backend (live or mock) and calls it. */
export const sources = new Proxy({} as SourcesApi, {
  get:
    (_t, prop: keyof SourcesApi) =>
    (...args: unknown[]) =>
      impl().then((a) => (a[prop] as (...x: unknown[]) => Promise<unknown>)(...args)),
});
