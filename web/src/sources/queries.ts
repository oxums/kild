// Query keys and hooks for the GitHub source.
import { useQuery } from "@tanstack/react-query";
import { queryClient } from "@/app/queryClient";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import type { GatesView } from "@/gates/api";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { errorText } from "@/panel/ops";
import { toast } from "@/ui/toast";
import { sources } from "./api";
import type { GitHubSources, SourceAccess } from "./types";

export const sk = {
  github: ["sources", "github"] as const,
  repos: (projectId: string) => ["sources", "github", "repos", projectId] as const,
};

export function useGitHubSources() {
  return useQuery({ queryKey: sk.github, queryFn: () => sources.github(), staleTime: 30_000, retry: false });
}

/** Repositories for the picker; refetched every `every` ms while `enabled` (0: never). */
export function useGitHubRepos(projectId: string, enabled: boolean, every: number) {
  return useQuery({
    queryKey: sk.repos(projectId),
    queryFn: () => sources.repos({ projectId: projectId || undefined }),
    enabled,
    staleTime: 15_000,
    retry: false,
    refetchInterval: enabled && every > 0 ? every : false,
  });
}

/** Re-reads the apps and repositories past the server's cache (after granting repositories on GitHub). */
export async function refreshGitHub(projectId?: string) {
  const s = await sources.github(true);
  queryClient.setQueryData(sk.github, s);
  const keys = projectId !== undefined ? [sk.repos(projectId)] : queryClient.getQueryCache().findAll({ queryKey: ["sources", "github", "repos"] }).map((q) => q.queryKey as ReturnType<typeof sk.repos>);
  // A list that can't be read (not shared, GitHub down) keeps what it had; the picker shows its own error on the next read.
  await Promise.allSettled(keys.map(async (k) => queryClient.setQueryData(k, await sources.repos({ projectId: k[3] || undefined, refresh: true }))));
  return s;
}

// ---- approve-from-GitHub's permission (core/gates/access.go) ----

const lastReady = new Map<string, boolean>();

/**
 * Puts a source's access into every cache that shows it: Settings › Sources and
 * open gates sheets. Returns true when it just turned ready (once per change,
 * however many surfaces listen).
 */
export function putAccess(a: SourceAccess): boolean {
  queryClient.setQueryData<GitHubSources>(sk.github, (s) => s && { ...s, apps: s.apps.map((x) => (x.instanceId === a.instanceId ? { ...x, access: a } : x)) });
  queryClient.setQueriesData<GatesView>({ queryKey: ["gates"] }, (v) => {
    if (!v?.github) return v;
    const list = v.github.access ?? [];
    const has = list.some((x) => x.instanceId === a.instanceId);
    return { ...v, github: { ...v.github, access: has ? list.map((x) => (x.instanceId === a.instanceId ? a : x)) : [...list, a] } };
  });
  const was = lastReady.get(a.instanceId);
  lastReady.set(a.instanceId, a.ready);
  return a.ready && was === false;
}

/** Remembers what a surface showed, so a later live change can tell "just fixed". */
export function seenAccess(list: readonly (SourceAccess | null | undefined)[]) {
  for (const a of list) if (a && !lastReady.has(a.instanceId)) lastReady.set(a.instanceId, a.ready);
}

/** Check again: asks GitHub now and updates every surface. */
export async function recheckAccess(): Promise<SourceAccess[]> {
  const list = await sources.access(true);
  for (const a of list) if (putAccess(a)) cheer(a);
  return list;
}

function cheer(a: SourceAccess) {
  toast({ tone: "success", title: "Approve from GitHub works", description: `${a.appName || "The GitHub App"} has ${a.permission} everywhere it is installed. Waiting deploys get their buttons now.` });
}

/** Keeps the access state live while mounted (source.access on the instance topic). */
export function useAccessLive() {
  useTopic("instance", (ev: Event) => {
    if (ev.kind !== "source.access" || ev.payload.case !== "json") return;
    const a = parseJsonBytes<SourceAccess>(ev.payload.value);
    if (a && putAccess(a)) cheer(a);
  });
}

/** Check again, for buttons, menus and the palette: says what is still missing. */
export async function checkAccessAgain() {
  try {
    const list = await recheckAccess();
    if (list.every((a) => a.ready)) return; // queries.ts celebrates the change
    const a = list.find((x) => !x.ready);
    toast({
      title: a?.error ? "Couldn't ask GitHub" : a?.pending === "app" ? "Still step 1: the App lacks the permission" : "Still step 2: an installation hasn't accepted",
      description: a?.error || "GitHub doesn't show the change yet. Finish the step on GitHub (and save), then check again.",
      duration: 3200,
    });
  } catch (err) {
    toast({ tone: "danger", title: "Couldn't check GitHub's permissions", description: errorText(err) });
  }
}
