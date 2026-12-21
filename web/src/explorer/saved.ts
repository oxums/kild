// Saved queries and log-based metrics on the server (core/api/ops_queries.go,
// D213, D279-D282). A saved query is private, shared with the project or with
// the workspace; dashboards, monitors and release analyses may follow it by id.
// The chips this browser kept in localStorage before (kild.query.saved) are
// offered for import once: importItems drops the ones already saved, and the
// server drops duplicates again. Live: query.saved.* on project.<id>.
import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import * as sdk from "@/gen/api/sdk.gen";
import type {
  LogMetricInput,
  LogMetricPreview,
  LogMetricPreviewInput,
  LogMetricView,
  QueryUser,
  SavedQueryImported,
  SavedQueryInput,
  SavedQueryPatch,
  SavedQueryUpdated,
  SavedQueryView,
} from "@/gen/api/types.gen";
import { useTopic } from "@/live/LiveProvider";
import { arr, o } from "@/traces/http";
import type { Chip } from "./lang";

export type { LogMetricView, QueryUser, SavedQueryView };
export type Share = SavedQueryView["share"];

export const LOCAL_SAVED = "kild.query.saved";
/** Set once the browser's chips were offered for import, so the offer comes once. */
export const LOCAL_OFFERED = "kild.query.saved.offered";

export const sk = {
  list: (projectId: string) => ["queries", "saved", projectId] as const,
  users: (id: string) => ["queries", "users", id] as const,
  metrics: (projectId: string) => ["queries", "metrics", projectId] as const,
};

export const savedApi = {
  list: async (projectId: string) => arr((await sdk.listSavedQueries({ ...o, query: { project: projectId } })).data.queries),
  create: async (body: SavedQueryInput) => (await sdk.createSavedQuery({ ...o, body })).data,
  update: async (id: string, body: SavedQueryPatch): Promise<SavedQueryUpdated> => (await sdk.updateSavedQuery({ ...o, path: { queryId: id }, body })).data,
  remove: async (id: string, name: string, detach: boolean) => void (await sdk.deleteSavedQuery({ ...o, path: { queryId: id }, query: { confirm: name, detach } })),
  users: async (id: string): Promise<QueryUser[]> => arr((await sdk.listSavedQueryUsers({ ...o, path: { queryId: id } })).data.users),
  import: async (projectId: string, items: Chip[]): Promise<SavedQueryImported> => (await sdk.importSavedQueries({ ...o, body: { projectId, items } })).data,
  metrics: async (projectId: string) => arr((await sdk.listLogMetrics({ ...o, path: { id: projectId } })).data.metrics),
  createMetric: async (projectId: string, body: LogMetricInput): Promise<LogMetricView> => (await sdk.createLogMetric({ ...o, path: { id: projectId }, body })).data,
  removeMetric: async (projectId: string, id: string, name: string) => void (await sdk.deleteLogMetric({ ...o, path: { id: projectId, metricId: id }, query: { confirm: name } })),
  preview: async (projectId: string, body: LogMetricPreviewInput): Promise<LogMetricPreview> => (await sdk.previewLogMetric({ ...o, path: { id: projectId }, body })).data,
};

/** The project's saved queries the viewer can read, refreshed when one shared with the project changes. */
export function useSavedQueries(projectId: string) {
  const qc = useQueryClient();
  useTopic(projectId ? `project.${projectId}` : null, (ev) => {
    if (ev.kind.startsWith("query.saved.")) void qc.invalidateQueries({ queryKey: sk.list(projectId) }, { cancelRefetch: false });
  });
  return useQuery({ queryKey: sk.list(projectId), queryFn: () => savedApi.list(projectId), enabled: !!projectId, staleTime: 30_000 });
}

export const useLogMetrics = (projectId: string, enabled = true) => useQuery({ queryKey: sk.metrics(projectId), queryFn: () => savedApi.metrics(projectId), enabled: !!projectId && enabled });

export const refreshSaved = (qc: QueryClient, projectId: string) => qc.invalidateQueries({ queryKey: sk.list(projectId) });

const norm = (q: string) => q.trim().replace(/\s+/g, " ");

/**
 * The browser's chips worth importing: not empty, not already saved (same
 * text), each text once. The server applies the same rule, so a rerun after a
 * half-finished import adds nothing twice.
 */
export function importItems(local: unknown, saved: { query: string }[]): Chip[] {
  const seen = new Set(saved.map((s) => norm(s.query)));
  const out: Chip[] = [];
  for (const c of Array.isArray(local) ? local : []) {
    if (!c || typeof c.query !== "string" || !norm(c.query)) continue;
    const q = norm(c.query);
    if (seen.has(q)) continue;
    seen.add(q);
    out.push({ title: typeof c.title === "string" && c.title.trim() ? c.title.trim() : q.slice(0, 60), query: c.query.trim() });
  }
  return out;
}

/** The chips this browser kept before saved queries moved to the server. */
export function localChips(storage: Pick<Storage, "getItem"> = localStorage): unknown[] {
  try {
    const v: unknown = JSON.parse(storage.getItem(LOCAL_SAVED) ?? "[]");
    return Array.isArray(v) ? v : [];
  } catch {
    return [];
  }
}

/** True the first time there are chips to import; marks the offer made. */
export function takeOffer(storage: Pick<Storage, "getItem" | "setItem"> = localStorage): boolean {
  if (storage.getItem(LOCAL_OFFERED) || localChips(storage).length === 0) return false;
  storage.setItem(LOCAL_OFFERED, new Date().toISOString());
  return true;
}

export const shareLabel: Record<Share, string> = { private: "Only me", project: "Project", workspace: "Workspace" };

export function userLine(u: QueryUser): string {
  const kind = u.kind === "release" ? "release analysis of" : u.kind;
  return u.hidden ? `A ${u.kind} you cannot see` : `${kind[0]!.toUpperCase()}${kind.slice(1)} “${u.name}”`;
}
