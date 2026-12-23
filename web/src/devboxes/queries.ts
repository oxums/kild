// Query cache and live updates of the Dev boxes page: one list request per
// project (every dev box, filtered on the client so Mine / Everyone switches
// without a request), one per opened dev box (its log and the owner's port
// URLs), one for prebuilds. Then devbox.* events on project.<id> keep them
// current; a reconnect refetches what the socket missed.
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { queryClient } from "@/app/queryClient";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { parseJsonBytes } from "@/live/frames";
import { getSetting } from "@/settings/store";
import { devboxesApi, type Devbox, type DevboxList, type DevboxPrebuilds, type DevboxView, type GitCredential, type Prebuild, type PrebuildConfig } from "./api";
import { busy } from "./logic";

export const qks = {
  list: (projectId: string) => ["devboxes", projectId] as const,
  box: (id: string) => ["devbox", id] as const,
  prebuilds: (projectId: string) => ["devbox-prebuilds", projectId] as const,
  prebuild: (id: string) => ["devbox-prebuild", id] as const,
  gitCreds: ["git-credentials"] as const,
};

/**
 * Every dev box of the project. devbox.updated carries the stored record, not
 * its sandbox's idle timer, so while one runs the list is also refetched every
 * ui.devboxes.list_refresh (0: off) to keep countdowns and idle stops right.
 */
export const useDevboxes = (projectId: string) =>
  useQuery({
    queryKey: qks.list(projectId),
    queryFn: () => devboxesApi.list(projectId, "all"),
    staleTime: Infinity,
    refetchInterval: (q) => {
      const every = getSetting("ui.devboxes.list_refresh");
      return every > 0 && q.state.data?.items.some((b) => b.state === "running") ? every : false;
    },
  });

/**
 * One dev box with its log. While it is busy the log is refetched every
 * ui.devboxes.log_refresh (0: on events only). A port changes without an event
 * (your app starts to listen, its machine comes back), so while one is not
 * ready the dev box is asked again as often as the list.
 */
export function useDevbox(id: string | undefined) {
  return useQuery({
    queryKey: qks.box(id ?? ""),
    queryFn: () => devboxesApi.get(id!),
    enabled: !!id,
    staleTime: Infinity,
    refetchInterval: (q) => {
      const every = getSetting("ui.devboxes.log_refresh");
      const b = q.state.data?.devbox;
      if (b?.state === "running" && b.ports?.some((p) => p.state !== "ready")) return getSetting("ui.devboxes.list_refresh") || false;
      return every > 0 && b && busy(b.state) ? every : false;
    },
  });
}

export const useDevboxPrebuilds = (projectId: string) => useQuery({ queryKey: qks.prebuilds(projectId), queryFn: () => devboxesApi.prebuilds(projectId), staleTime: Infinity });
export const usePrebuild = (id: string | undefined) => useQuery({ queryKey: qks.prebuild(id ?? ""), queryFn: () => devboxesApi.prebuild(id!), enabled: !!id, staleTime: 5_000 });

/** Events carry no openUrl (it holds the owner's token): keep the ones the owner's GET gave. */
function keepOpenUrls(next: Devbox, prev?: Devbox): Devbox {
  if (!prev?.ports?.length || !next.ports?.length) return next;
  const byPort = new Map(prev.ports.map((p) => [p.port, p.openUrl]));
  return { ...next, ports: next.ports.map((p) => (p.openUrl || !byPort.get(p.port) || !p.url ? p : { ...p, openUrl: byPort.get(p.port) })) };
}

/** Events carry the stored record without its sandbox's idle timer: a box still running keeps the countdown it had. */
function keepIdle(next: Devbox, prev?: Devbox): Devbox {
  if (!prev || next.state !== "running" || prev.state !== "running" || next.idleAt || next.idleReason) return next;
  return { ...next, idleAt: prev.idleAt, idleReason: prev.idleReason };
}

/** Puts a dev box into the cached list (newest first) and its open view. */
export function putDevbox(next: Devbox) {
  const b = keepIdle(next, devboxOf(next.projectId, next.id));
  queryClient.setQueryData<DevboxList>(qks.list(b.projectId), (l) =>
    l ? { ...l, items: l.items.some((x) => x.id === b.id) ? l.items.map((x) => (x.id === b.id ? b : x)) : [b, ...l.items] } : l,
  );
  const v = queryClient.getQueryData<DevboxView>(qks.box(b.id));
  if (!v) return;
  queryClient.setQueryData<DevboxView>(qks.box(b.id), { ...v, devbox: keepOpenUrls(b, v.devbox) });
  // A new state or step means new log lines and maybe new ports: one GET for the open dev box only.
  if (v.devbox.state !== b.state || v.devbox.step !== b.step || (b.ports?.length ?? 0) !== (v.devbox.ports?.length ?? 0)) void queryClient.invalidateQueries({ queryKey: qks.box(b.id) });
}

export function dropDevbox(projectId: string, id: string) {
  queryClient.setQueryData<DevboxList>(qks.list(projectId), (l) => (l ? { ...l, items: l.items.filter((x) => x.id !== id) } : l));
  queryClient.removeQueries({ queryKey: qks.box(id) });
}

export const devboxOf = (projectId: string, id: string) => queryClient.getQueryData<DevboxList>(qks.list(projectId))?.items.find((x) => x.id === id);

export function putPrebuild(projectId: string, p: Prebuild) {
  queryClient.setQueryData<DevboxPrebuilds>(qks.prebuilds(projectId), (d) => {
    if (!d) return d;
    const { log: _log, ...row } = p;
    return { ...d, items: d.items.some((x) => x.id === p.id) ? d.items.map((x) => (x.id === p.id ? row : x)) : [row, ...d.items] };
  });
  if (queryClient.getQueryData(qks.prebuild(p.id))) void queryClient.invalidateQueries({ queryKey: qks.prebuild(p.id) });
}

export function dropPrebuild(projectId: string, id: string) {
  queryClient.setQueryData<DevboxPrebuilds>(qks.prebuilds(projectId), (d) => (d ? { ...d, items: d.items.filter((x) => x.id !== id) } : d));
  queryClient.removeQueries({ queryKey: qks.prebuild(id) });
}

export const putPrebuildSettings = (projectId: string, c: PrebuildConfig) =>
  queryClient.setQueryData<DevboxPrebuilds>(qks.prebuilds(projectId), (d) => (d ? { ...d, settings: { ...c, targets: c.targets ?? [] } } : d));

export function useDevboxesLive(projectId: string) {
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (status === "open" && was.current !== "open" && was.current !== "connecting") {
      void queryClient.invalidateQueries({ queryKey: qks.list(projectId) });
      void queryClient.invalidateQueries({ queryKey: qks.prebuilds(projectId) });
      void queryClient.invalidateQueries({ queryKey: ["devbox"] });
    }
    was.current = status;
  }, [status, projectId]);
  useTopic(`project.${projectId}`, (ev) => {
    switch (ev.kind) {
      case "devbox.deleted":
        return dropDevbox(projectId, ev.id);
      case "devbox.updated":
        if (ev.payload.case === "json") putDevbox(parseJsonBytes<Devbox>(ev.payload.value));
        return;
      case "devbox.prebuild.updated":
        if (ev.payload.case === "json") putPrebuild(projectId, parseJsonBytes<Prebuild>(ev.payload.value));
        return;
      case "devbox.prebuild.deleted":
        return dropPrebuild(projectId, ev.id);
      case "devbox.prebuilds.updated":
        if (ev.payload.case === "json") putPrebuildSettings(projectId, parseJsonBytes<PrebuildConfig>(ev.payload.value));
    }
  });
}

/** Your git credentials (D306): one request, then devbox.git_credential.updated on user.<id> keeps them current. */
export const useGitCredentials = () => useQuery({ queryKey: qks.gitCreds, queryFn: () => devboxesApi.gitCredentials(), staleTime: Infinity });

/** Puts a saved credential into the cache (sorted by host) and refreshes open dev boxes' push state. */
export function putGitCredential(c: GitCredential) {
  queryClient.setQueryData<GitCredential[]>(qks.gitCreds, (l) => (l ? [...l.filter((x) => x.host !== c.host), c].sort((a, b) => a.host.localeCompare(b.host)) : l));
  void queryClient.invalidateQueries({ queryKey: ["devbox"] });
}

export function dropGitCredential(host: string) {
  queryClient.setQueryData<GitCredential[]>(qks.gitCreds, (l) => l?.filter((x) => x.host !== host));
  void queryClient.invalidateQueries({ queryKey: ["devbox"] });
}

/** A credential changed elsewhere (another tab, the CLI, a refused push): refetch it and the open dev boxes' push state. */
export function useGitCredentialsLive() {
  useTopic("user", (ev) => {
    if (ev.kind !== "devbox.git_credential.updated") return;
    void queryClient.invalidateQueries({ queryKey: qks.gitCreds });
    void queryClient.invalidateQueries({ queryKey: ["devbox"] });
  });
}
