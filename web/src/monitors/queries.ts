// Query keys, hooks, cache reducers and the monitor actions. Live events
// (live.ts) and this tab's own answers go through the same reducers.
import { useInfiniteQuery, useQuery, type QueryClient } from "@tanstack/react-query";
import { errText } from "@/traces/http";
import { obsSetting, useObsSetting } from "@/traces/settings";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { monitorsApi } from "./api";
import { sortMonitors, toInput } from "./logic";
import type { AlertState, Monitor, MonitorInput } from "./types";

export const mk = {
  all: ["monitors"] as const,
  list: (projectId: string) => ["monitors", "list", projectId] as const,
  history: (projectId: string, id: string) => ["monitors", "history", projectId, id] as const,
  alerts: (projectId: string) => ["monitors", "alerts", projectId] as const,
};

export const useMonitors = (projectId: string) => useQuery({ queryKey: mk.list(projectId), queryFn: () => monitorsApi.list(projectId), staleTime: Infinity });

export function useHistory(projectId: string, id: string) {
  const limit = useObsSetting("ui.monitors.history_page");
  return useInfiniteQuery({
    queryKey: mk.history(projectId, id),
    queryFn: ({ pageParam }) => monitorsApi.history(projectId, id, { cursor: pageParam, limit }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next,
    staleTime: 10_000,
  });
}

export function useAlerts(projectId: string) {
  const limit = useObsSetting("ui.monitors.history_page");
  return useInfiniteQuery({
    queryKey: mk.alerts(projectId),
    queryFn: ({ pageParam }) => monitorsApi.alerts(projectId, { cursor: pageParam, limit }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next,
    staleTime: 10_000,
  });
}

// ---------------------------------------------------------------- reducers

export function putMonitor(qc: QueryClient, m: Monitor) {
  qc.setQueryData<Monitor[]>(mk.list(m.projectId), (l) => {
    if (!l) return l;
    const i = l.findIndex((x) => x.id === m.id);
    if (i >= 0 && Date.parse(l[i]!.updatedAt) > Date.parse(m.updatedAt)) return l;
    return sortMonitors(i < 0 ? [...l, m] : l.map((x) => (x.id === m.id ? m : x)));
  });
  void qc.invalidateQueries({ queryKey: mk.alerts(m.projectId) });
}

export function putState(qc: QueryClient, projectId: string, id: string, state: AlertState) {
  qc.setQueryData<Monitor[]>(mk.list(projectId), (l) => (l ? sortMonitors(l.map((x) => (x.id === id ? { ...x, state } : x))) : l));
  void qc.invalidateQueries({ queryKey: mk.history(projectId, id) });
  void qc.invalidateQueries({ queryKey: mk.alerts(projectId) });
}

export function dropMonitor(qc: QueryClient, projectId: string, id: string) {
  qc.setQueryData<Monitor[]>(mk.list(projectId), (l) => l?.filter((x) => x.id !== id));
  qc.removeQueries({ queryKey: mk.history(projectId, id) });
  void qc.invalidateQueries({ queryKey: mk.alerts(projectId) });
}

export const cachedMonitor = (qc: QueryClient, projectId: string, id: string) => qc.getQueryData<Monitor[]>(mk.list(projectId))?.find((m) => m.id === id);

// ---------------------------------------------------------------- actions

export async function saveMonitor(qc: QueryClient, projectId: string, id: string | null, input: MonitorInput): Promise<Monitor> {
  const m = id ? await monitorsApi.update(projectId, id, input) : await monitorsApi.create(projectId, input);
  putMonitor(qc, m);
  toast({ tone: "success", title: id ? `Saved “${m.name}”` : `Created “${m.name}”`, description: m.state?.message });
  return m;
}

export async function deleteMonitor(qc: QueryClient, m: Monitor): Promise<boolean> {
  const ok = await confirm({
    title: `Delete “${m.name}”?`,
    body: "Kild stops evaluating it at once and deletes its alert state and history. Notifications already sent stay where they landed. This can't be undone; to stop it for a while, disable it instead.",
    confirmLabel: "Delete monitor",
    danger: true,
    typeToConfirm: m.name,
  });
  if (!ok) return false;
  try {
    await monitorsApi.remove(m.projectId, m.id, m.name);
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't delete “${m.name}”`, description: errText(err) });
    return false;
  }
  dropMonitor(qc, m.projectId, m.id);
  toast({ tone: "success", title: `Deleted “${m.name}”` });
  return true;
}

export async function setEnabled(qc: QueryClient, m: Monitor, enabled: boolean): Promise<void> {
  try {
    putMonitor(qc, await monitorsApi.update(m.projectId, m.id, { ...toInput(m), enabled }));
    toast({ title: enabled ? `Enabled “${m.name}”` : `Disabled “${m.name}”`, description: enabled ? "It is evaluated again from its next interval." : "Not evaluated and never notifies until you enable it again.", undo: () => setEnabled(qc, { ...m, enabled }, !enabled) });
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't ${enabled ? "enable" : "disable"} “${m.name}”`, description: errText(err) });
  }
}

export async function ackMonitor(qc: QueryClient, m: Monitor, on: boolean): Promise<void> {
  try {
    putState(qc, m.projectId, m.id, await monitorsApi.ack(m.projectId, m.id, on));
    toast({ title: on ? `Acknowledged “${m.name}”` : `Unacknowledged “${m.name}”`, description: on ? "No repeat notifications until it resolves." : "Repeat notifications resume while it fires." });
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't ${on ? "acknowledge" : "unacknowledge"} “${m.name}”`, description: errText(err) });
  }
}

export async function silenceMonitor(qc: QueryClient, m: Monitor, by: { until?: string; durationSeconds?: number }, label: string): Promise<void> {
  try {
    putState(qc, m.projectId, m.id, await monitorsApi.silence(m.projectId, m.id, by));
    toast({ title: `Silenced “${m.name}” ${label}`, description: "It keeps evaluating and the activity feed records changes, but nothing notifies.", undo: () => unsilenceMonitor(qc, m) });
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't silence “${m.name}”`, description: errText(err) });
  }
}

export async function unsilenceMonitor(qc: QueryClient, m: Monitor): Promise<void> {
  try {
    putState(qc, m.projectId, m.id, await monitorsApi.unsilence(m.projectId, m.id));
    toast({ title: `Unsilenced “${m.name}”`, description: "Notifications resume." });
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't unsilence “${m.name}”`, description: errText(err) });
  }
}

/** Silence presets from ui.monitors.silence_presets (hours). In render pass `s` from useObsSetting. */
export const silencePresets = (s = obsSetting("ui.monitors.silence_presets")) =>
  s
    .split(",")
    .map((x) => Number(x.trim()))
    .filter((h) => Number.isFinite(h) && h > 0)
    .map((h) => ({ seconds: Math.round(h * 3600), label: h < 1 ? `${Math.round(h * 60)}m` : h % 24 === 0 && h >= 24 ? `${h / 24}d` : `${h}h` }));
