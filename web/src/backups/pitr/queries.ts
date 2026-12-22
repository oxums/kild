// Status and timeline of a database's archive. pitr.status events (at most one
// per pitr.status_interval) patch the status in place; the timeline is only
// read again when its shape changes: another archive, another state, a base
// backup made or removed.
import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { useSetting } from "@/settings/store";
import type { Backup } from "../types";
import { pitrApi, type LiveStatus, type PitrStatus, type PitrTimeline } from "./api";

export const pk = {
  status: (envId: string, rid: string) => ["backups", "pitr", envId, rid] as const,
  timeline: (envId: string, rid: string) => ["backups", "pitr-timeline", envId, rid] as const,
};

export function applyPitrEvent(qc: QueryClient, envId: string, rid: string, ev: Event) {
  const body = <T>() => (ev.payload.case === "json" ? parseJsonBytes<T>(ev.payload.value) : undefined);
  const again = (key: readonly unknown[]) => void qc.invalidateQueries({ queryKey: key });
  if (ev.kind === "pitr.status") {
    const live = ev.id === rid ? body<LiveStatus>() : undefined;
    const old = qc.getQueryData<PitrStatus>(pk.status(envId, rid));
    if (!live || !old) return;
    // The event knows the current archive only: what older ones cover stays.
    const next: PitrStatus = { ...old, state: live.state, chainId: live.chainId, problem: live.problem, coveredAt: live.coveredAt ?? old.coveredAt, earliest: live.earliest ?? old.earliest, enabled: live.state !== "off" };
    qc.setQueryData(pk.status(envId, rid), next);
    if (next.enabled !== old.enabled) again(pk.status(envId, rid));
    if (next.state !== old.state || next.chainId !== old.chainId) again(pk.timeline(envId, rid));
  } else if (ev.kind === "backup.created" || ev.kind === "backup.updated") {
    const b = body<Backup>();
    if (b?.method !== "base" || b.resourceId !== rid) return;
    again(pk.timeline(envId, rid));
    if (b.state === "succeeded") again(pk.status(envId, rid));
  } else if (ev.kind === "backup.deleted" && qc.getQueryData<PitrTimeline>(pk.timeline(envId, rid))?.bases.some((b) => b.backupId === ev.id)) {
    again(pk.timeline(envId, rid));
    again(pk.status(envId, rid));
  }
}

/** A database's archive, live while mounted. */
export function usePitr(envId: string, rid: string, enabled = true) {
  const qc = useQueryClient();
  const offline = useLiveStatus() !== "open";
  const every = useSetting("ui.backups.poll_interval");
  useTopic(enabled ? `env.${envId}` : null, (ev) => applyPitrEvent(qc, envId, rid, ev));
  return useQuery({ queryKey: pk.status(envId, rid), queryFn: () => pitrApi.status(envId, rid), enabled, staleTime: 30_000, refetchInterval: (q) => (offline && q.state.data?.enabled ? every : false) });
}

export const usePitrTimeline = (envId: string, rid: string, enabled = true) => useQuery({ queryKey: pk.timeline(envId, rid), queryFn: () => pitrApi.timeline(envId, rid), enabled, staleTime: 30_000 });
