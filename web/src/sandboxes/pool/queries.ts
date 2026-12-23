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

/** The settings its numbers and its reason come from. The server sends no pool event when only one of them changed. */
const ABOUT = /^(sandbox\.(pool|snapshot)\.|(sandbox\.(backend|enabled)|flags\.snapshots)$)/;

export function usePool(enabled: boolean) {
  const status = useLiveStatus();
  const was = useRef(status);
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => {
    if (enabled && status === "open" && was.current !== "open" && was.current !== "connecting") void readPool();
    was.current = status;
  }, [status, enabled]);
  const soon = () => {
    timer.current ??= setTimeout(() => {
      timer.current = undefined;
      void readPool();
    }, getSetting("ui.sandboxes.pool_refresh"));
  };
  useTopic(enabled ? "nodes" : null, (ev) => ev.kind === "sandbox.pool.changed" && soon());
  useTopic(enabled ? "config.instance" : null, (ev) => ev.kind === "config.changed" && ABOUT.test(ev.id) && soon());
  useEffect(
    () => () => {
      clearTimeout(timer.current);
      timer.current = undefined;
    },
    [],
  );
  return useQuery({ queryKey: poolKey, queryFn: () => poolApi.get(), enabled, retry: false });
}
