// Query cache and live updates of a function: one GET for the function, one
// for the runners, one page of invocations; then function.invocation events on
// env.<id> put new invocations on top, and deployment events refetch the
// function (its serving and latest deployments). A reconnect refetches.
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { queryClient } from "@/app/queryClient";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { parseJsonBytes } from "@/live/frames";
import { getSetting } from "@/settings/store";
import { functionsApi, type FunctionView, type Invocation } from "./api";
import { prepend } from "./logic";

export const qkf = {
  fn: (id: string) => ["function", id] as const,
  runners: ["function-runners"] as const,
  invocations: (id: string) => ["function-invocations", id] as const,
  queues: (envId: string) => ["queues", envId] as const,
  connections: (id: string) => ["function-connections", id] as const,
};

export const useFunction = (id: string, enabled = true) => useQuery({ queryKey: qkf.fn(id), queryFn: () => functionsApi.get(id), staleTime: 10_000, enabled });
export const useRunners = (enabled = true) => useQuery({ queryKey: qkf.runners, queryFn: functionsApi.runners, staleTime: 30_000, enabled });
/** Each function's cursor to its next older page of invocations ("" when there is none). */
export const olderCursor = new Map<string, string>();
export const useInvocations = (id: string) =>
  useQuery({
    queryKey: qkf.invocations(id),
    queryFn: async () => {
      const page = await functionsApi.invocations(id, undefined, getSetting("ui.functions.invocations.page"));
      olderCursor.set(id, page.next ?? "");
      return page.items;
    },
    staleTime: Infinity,
  });
export const useQueues = (envId: string) => useQuery({ queryKey: qkf.queues(envId), queryFn: () => functionsApi.queues(envId), staleTime: 5_000 });
export const useConnections = (id: string) => useQuery({ queryKey: qkf.connections(id), queryFn: () => functionsApi.connections(id), refetchOnMount: "always" });

export const putFunction = (fn: FunctionView) => queryClient.setQueryData(qkf.fn(fn.id), fn);

export function useFunctionLive(envId: string, id: string) {
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (status === "open" && was.current !== "open" && was.current !== "connecting") {
      void queryClient.invalidateQueries({ queryKey: qkf.fn(id) });
      void queryClient.invalidateQueries({ queryKey: qkf.invocations(id) });
      void queryClient.invalidateQueries({ queryKey: qkf.connections(id) });
    }
    was.current = status;
  }, [status, id]);
  useTopic(`env.${envId}`, (ev) => {
    if (ev.kind === "function.invocation" && ev.payload.case === "json") {
      const inv = parseJsonBytes<Invocation>(ev.payload.value);
      if (inv.functionId !== id) return;
      queryClient.setQueryData<Invocation[]>(qkf.invocations(id), (l) => prepend(l, inv, getSetting("ui.functions.invocations.page")));
      if (inv.trigger === "queue") void queryClient.invalidateQueries({ queryKey: qkf.queues(envId) });
      return;
    }
    const deployed = ev.kind.startsWith("deployment.");
    if (deployed) void queryClient.invalidateQueries({ queryKey: qkf.fn(id) });
    // Every applied changeset moves the environment's head; a first deployment gives the function its token.
    if (deployed || ev.kind === "environment.updated") void queryClient.invalidateQueries({ queryKey: qkf.connections(id) });
  });
}
