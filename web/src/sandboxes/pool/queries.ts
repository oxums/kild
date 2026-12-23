// Query cache and live updates of the warm pool: the event says only that
// something changed, so the pool is read again, at most once per ui.sandboxes.pool_refresh.
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { queryClient } from "@/app/queryClient";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { getSetting } from "@/settings/store";
import { poolApi, type SandboxPool } from "./api";

export const poolKey = ["sandbox-pool"] as const;

export const readPool = () => queryClient.invalidateQueries({ queryKey: poolKey });
export const putPool = (p: SandboxPool) => queryClient.setQueryData<SandboxPool>(poolKey, p);
export const dropTemplate = (id: string) => queryClient.setQueryData<SandboxPool>(poolKey, (p) => p && { ...p, templates: p.templates.filter((t) => t.id !== id) });

export function usePool(enabled: boolean) {
  const status = useLiveStatus();
  const was = useRef(status);
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => {
    if (enabled && status === "open" && was.current !== "open" && was.current !== "connecting") void readPool();
    was.current = status;
  }, [status, enabled]);
  useTopic(enabled ? "nodes" : null, (ev) => {
    if (ev.kind !== "sandbox.pool.changed") return;
    timer.current ??= setTimeout(() => {
      timer.current = undefined;
      void readPool();
    }, getSetting("ui.sandboxes.pool_refresh"));
  });
  useEffect(
    () => () => {
      clearTimeout(timer.current);
      timer.current = undefined;
    },
    [],
  );
  return useQuery({ queryKey: poolKey, queryFn: () => poolApi.get(), enabled, retry: false });
}
