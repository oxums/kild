// Query keys and hooks for the GitHub source.
import { useQuery } from "@tanstack/react-query";
import { queryClient } from "@/app/queryClient";
import { sources } from "./api";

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
