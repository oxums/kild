// Query cache and live updates of the component index: one list request, kept
// current by component.index events (an installation's progress is written into
// the cache as it arrives; its end and a changed list are read again) and read
// again after a reconnect. Shared by Browse and the Components page.
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { packagesKey } from "../api";
import { indexApi, type IndexDetail, type IndexItem, type IndexList, type IndexOperation } from "./api";
import { laterOperation } from "./logic";

export const ik = {
  all: ["component-index"] as const,
  list: ["component-index", "list"] as const,
  detail: (id: string, index = "") => ["component-index", "detail", id, index] as const,
};

export const useIndexList = (enabled: boolean) => useQuery({ queryKey: ik.list, queryFn: () => indexApi.list(), enabled, retry: false });
export const useIndexDetail = (id: string | undefined, index: string | undefined) =>
  useQuery({ queryKey: ik.detail(id ?? "", index), queryFn: () => indexApi.get(id!, index), enabled: !!id, retry: false });

const again = () => void queryClient.invalidateQueries({ queryKey: ik.all });

/** Changes one component wherever it is cached. */
export function patchItem(id: string, index: string, to: (i: IndexItem) => Partial<IndexItem>) {
  const is = (i: IndexItem) => i.id === id && i.index === index;
  queryClient.setQueryData<IndexList>(ik.list, (l) => l && { ...l, items: l.items.map((i) => (is(i) ? { ...i, ...to(i) } : i)) });
  queryClient.setQueriesData<IndexDetail>({ queryKey: [...ik.all, "detail"] }, (d) => (d && is(d) ? { ...d, ...to(d) } : d));
}

export const putOperation = (op: IndexOperation) => patchItem(op.component, op.index, (i) => ({ operation: laterOperation(i.operation, op) }));

/** Keeps the index current while mounted. */
export function useIndexLive(enabled: boolean) {
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (enabled && status === "open" && was.current !== "open" && was.current !== "connecting") again();
    was.current = status;
  }, [status, enabled]);
  useTopic(enabled ? "instance" : null, (ev) => {
    // An instance added or deleted decides between "Set up" and "Open".
    if (ev.kind === "component.created" || ev.kind === "component.deleted") return again();
    if (ev.kind !== "component.index") return;
    const op = ev.payload.case === "json" ? parseJsonBytes<IndexOperation | null>(ev.payload.value) : null;
    if (op) putOperation(op);
    if (op && !op.finishedAt) return;
    again();
    if (op) {
      void queryClient.invalidateQueries({ queryKey: packagesKey });
      void queryClient.invalidateQueries({ queryKey: qk.components }); // its add form is in the catalog now
    }
  });
}
