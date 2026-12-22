// Query cache and live updates of the Sandboxes tab: one list request per
// environment for sandboxes and one for snapshots, then sandbox.* events on
// env.<id> keep them current (a reconnect refetches what the socket missed).
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { queryClient } from "@/app/queryClient";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { parseJsonBytes } from "@/live/frames";
import { sandboxesApi, type Sandbox, type SandboxSnapshot } from "./api";

export const qks = {
  list: (envId: string) => ["sandboxes", envId] as const,
  snapshots: (envId: string) => ["sandbox-snapshots", envId] as const,
  defaults: (envId: string) => ["sandbox-defaults", envId] as const,
};

export const useSandboxes = (envId: string) => useQuery({ queryKey: qks.list(envId), queryFn: () => sandboxesApi.list(envId, (d) => queryClient.setQueryData(qks.defaults(envId), d)), staleTime: Infinity });
/** The environment's sandbox.* defaults, shown as the create dialog's placeholders. */
export const useSandboxDefaults = (envId: string, enabled: boolean) =>
  useQuery({ queryKey: qks.defaults(envId), queryFn: () => sandboxesApi.defaults(envId), staleTime: 30_000, enabled });
export const useSandboxSnapshots = (envId: string) => useQuery({ queryKey: qks.snapshots(envId), queryFn: () => sandboxesApi.snapshots(envId), staleTime: Infinity });

/** Puts a sandbox into the cached list (newest first), replacing the old copy. */
export function putSandbox(envId: string, s: Sandbox) {
  queryClient.setQueryData<Sandbox[]>(qks.list(envId), (l) => (l ? (l.some((x) => x.id === s.id) ? l.map((x) => (x.id === s.id ? s : x)) : [s, ...l]) : l));
}
export const dropSandbox = (envId: string, id: string) => queryClient.setQueryData<Sandbox[]>(qks.list(envId), (l) => l?.filter((x) => x.id !== id));
export function putSnapshot(envId: string, s: SandboxSnapshot) {
  queryClient.setQueryData<SandboxSnapshot[]>(qks.snapshots(envId), (l) => (l ? (l.some((x) => x.id === s.id) ? l.map((x) => (x.id === s.id ? s : x)) : [s, ...l]) : l));
}
export const dropSnapshot = (envId: string, id: string) => queryClient.setQueryData<SandboxSnapshot[]>(qks.snapshots(envId), (l) => l?.filter((x) => x.id !== id));
export const sandboxOf = (envId: string, id: string) => queryClient.getQueryData<Sandbox[]>(qks.list(envId))?.find((x) => x.id === id);

export function useSandboxesLive(envId: string) {
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (status === "open" && was.current !== "open" && was.current !== "connecting") {
      void queryClient.invalidateQueries({ queryKey: qks.list(envId) });
      void queryClient.invalidateQueries({ queryKey: qks.snapshots(envId) });
    }
    was.current = status;
  }, [status, envId]);
  useTopic(`env.${envId}`, (ev) => {
    switch (ev.kind) {
      case "sandbox.deleted":
        return dropSandbox(envId, ev.id);
      case "sandbox.snapshot.deleted":
        return dropSnapshot(envId, ev.id);
      case "sandbox.updated":
        if (ev.payload.case === "json") putSandbox(envId, parseJsonBytes<Sandbox>(ev.payload.value));
        return;
      case "sandbox.snapshot.updated":
        if (ev.payload.case === "json") putSnapshot(envId, parseJsonBytes<SandboxSnapshot>(ev.payload.value));
    }
  });
}
