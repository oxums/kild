// Query keys, hooks and actions of dashboards, and each panel's data query.
import { keepPreviousData, useQuery, type QueryClient } from "@tanstack/react-query";
import { queryApi, type QueryResult } from "@/explorer/api";
import { telemetry } from "@/traces/api";
import { errText } from "@/traces/http";
import type { LogRecord, Series, TraceSummary } from "@/traces/types";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { dashboardsApi } from "./api";
import { bucketCounts, RANGE_MS } from "./logic";
import type { Dashboard, DashboardInput, DashRange, Panel } from "./types";

export const dk = {
  all: ["dashboards"] as const,
  list: (projectId: string) => ["dashboards", "list", projectId] as const,
  one: (projectId: string, id: string) => ["dashboards", "one", projectId, id] as const,
  data: ["dashboards", "data"] as const,
};

export const useDashboards = (projectId: string) => useQuery({ queryKey: dk.list(projectId), queryFn: () => dashboardsApi.list(projectId), staleTime: 60_000 });
export const useDashboard = (projectId: string, id: string) => useQuery({ queryKey: dk.one(projectId, id), queryFn: () => dashboardsApi.get(projectId, id), staleTime: 60_000 });

export type PanelData =
  | { type: "series"; series: Series[] }
  | { type: "logs"; items: LogRecord[] }
  | { type: "traces"; items: TraceSummary[] }
  | { type: "query"; result: QueryResult };

/** What a panel shows, refreshed every `refreshMs` (0: never). The range is relative to each fetch. */
export function usePanelData(projectId: string, env: string | undefined, p: Pick<Panel, "kind" | "signal" | "query" | "aggregate" | "groupBy">, range: DashRange, refreshMs: number, limit: number) {
  return useQuery({
    queryKey: [...dk.data, projectId, env ?? "", p.kind, p.signal, p.query, p.aggregate ?? "", p.groupBy ?? "", range, limit],
    queryFn: async (): Promise<PanelData> => {
      const end = Date.now();
      const start = end - RANGE_MS[range];
      if (p.signal === "query") return { type: "query", result: await queryApi.run(projectId, { query: p.query, environment: env, start, end }) };
      if (p.kind === "logs") return { type: "logs", items: (await telemetry.logs(projectId, { q: p.query, environment: env, start, end, limit })).items };
      if (p.kind === "traces") return { type: "traces", items: await telemetry.traces(projectId, { q: p.query, environment: env, start, end, limit }) };
      if (p.signal === "logs") {
        const c = await telemetry.logCount(projectId, { q: p.query, environment: env, start, end });
        return { type: "series", series: [{ name: "lines", labels: {}, points: c.points ?? [] }] };
      }
      if (p.signal === "traces") {
        // shortcut: counts from one search page (traces.search.max); a server count endpoint would be exact.
        const items = await telemetry.traces(projectId, { q: p.query, environment: env, start, end, limit: 1000 });
        return { type: "series", series: [{ name: "traces", labels: {}, points: bucketCounts(items.map((t) => t.startMs), start, end) }] };
      }
      return { type: "series", series: await telemetry.metrics(projectId, { q: p.query, environment: env, start, end, aggregate: p.aggregate, groupBy: p.groupBy || undefined }) };
    },
    refetchInterval: refreshMs || false,
    placeholderData: keepPreviousData,
    staleTime: 5_000,
    retry: 1,
  });
}

// ---------------------------------------------------------------- reducers

export function putDashboard(qc: QueryClient, d: Dashboard) {
  qc.setQueryData(dk.one(d.projectId, d.id), d);
  qc.setQueryData<Dashboard[]>(dk.list(d.projectId), (l) => {
    if (!l) return l;
    const lite = { ...d, panels: [] };
    const i = l.findIndex((x) => x.id === d.id);
    const next = i < 0 ? [...l, lite] : l.map((x) => (x.id === d.id ? lite : x));
    return [...next.filter((x) => x.builtin), ...next.filter((x) => !x.builtin).sort((a, b) => a.name.localeCompare(b.name))];
  });
}

export function dropDashboard(qc: QueryClient, projectId: string, id: string) {
  qc.setQueryData<Dashboard[]>(dk.list(projectId), (l) => l?.filter((x) => x.id !== id));
  qc.removeQueries({ queryKey: dk.one(projectId, id) });
}

export const toInput = (d: Dashboard): DashboardInput => ({ name: d.name, description: d.description, shared: d.shared, serviceId: d.serviceId, range: d.range, refreshSeconds: d.refreshSeconds, panels: d.panels });

// ---------------------------------------------------------------- actions

export async function createDashboard(qc: QueryClient, projectId: string, input: DashboardInput): Promise<Dashboard> {
  const d = await dashboardsApi.create(projectId, input);
  putDashboard(qc, d);
  return d;
}

export async function saveDashboard(qc: QueryClient, d: Dashboard, input: DashboardInput): Promise<Dashboard> {
  const next = await dashboardsApi.update(d.projectId, d.id, input);
  putDashboard(qc, next);
  return next;
}

export async function duplicateDashboard(qc: QueryClient, d: Dashboard, opts: { name?: string; shared?: boolean } = {}): Promise<Dashboard | null> {
  try {
    const copy = await dashboardsApi.duplicate(d.projectId, d.id, opts);
    putDashboard(qc, copy);
    toast({ tone: "success", title: `Duplicated as “${copy.name}”`, description: copy.shared ? "Shared with the project." : "Private to you; share it from its menu." });
    return copy;
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't duplicate “${d.name}”`, description: errText(err) });
    return null;
  }
}

export async function setShared(qc: QueryClient, d: Dashboard, shared: boolean): Promise<void> {
  try {
    // A list entry has no panels: read the whole dashboard before replacing it.
    const full = d.panels.length ? d : await dashboardsApi.get(d.projectId, d.id);
    await saveDashboard(qc, full, { ...toInput(full), shared });
    toast({ tone: "success", title: shared ? `Shared “${d.name}”` : `“${d.name}” is private`, description: shared ? "Everyone in the project sees it; editors may change it." : "Only you see it now." });
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't ${shared ? "share" : "unshare"} “${d.name}”`, description: errText(err) });
  }
}

export async function deleteDashboard(qc: QueryClient, d: Dashboard): Promise<boolean> {
  const ok = await confirm({
    title: `Delete “${d.name}”?`,
    body: `${d.shared ? "It disappears for everyone in the project. " : ""}Its panels and layout go with it; the data they chart stays. This can't be undone.`,
    confirmLabel: "Delete dashboard",
    danger: true,
    typeToConfirm: d.name,
  });
  if (!ok) return false;
  try {
    await dashboardsApi.remove(d.projectId, d.id, d.name);
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't delete “${d.name}”`, description: errText(err) });
    return false;
  }
  dropDashboard(qc, d.projectId, d.id);
  toast({ tone: "success", title: `Deleted “${d.name}”` });
  return true;
}
